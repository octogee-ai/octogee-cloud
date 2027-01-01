package conformance_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func watch(from uint64, timeout int) string {
	return fmt.Sprintf("%s?watch=true&resourceVersion=%d&timeoutSeconds=%d", list, from, timeout)
}

func TestWatchWindow(t *testing.T) {
	for name, writing := range map[string]bool{"while writes keep arriving": true, "in an idle service": false} {
		t.Run(name, func(t *testing.T) {
			s := start(t, 1, "PROVISIONING_CHANGE_RETENTION_SECONDS=2")[0]
			from := version(t, s.get(t, list))
			s.request(t, "GET", watch(999999999999, 0), writer, nil, 410).problem(t, "resource-version-expired")
			s.put(t, "old", spec("old"), 201)
			s.get(t, watch(from, 0))
			deadline := time.Now().Add(15 * time.Second)
			for i := 0; ; i++ {
				time.Sleep(250 * time.Millisecond)
				if writing {
					uid := fmt.Sprintf("later-%d", i)
					s.put(t, uid, spec(uid), 201)
				}
				r, err := s.send(t.Context(), "GET", watch(from, 0), writer, nil)
				check(t, err)
				if r.status == 410 {
					r.problem(t, "resource-version-expired")
					break
				}
				if r.status != 200 || time.Now().After(deadline) {
					t.Fatalf("expired watch returned %d", r.status)
				}
			}
			s.get(t, watch(version(t, s.get(t, list)), 0))
		})
	}
}

func TestDeletionWakesWaiterAndFencesOldRevision(t *testing.T) {
	s := start(t, 1)[0]
	const uid = "returning"
	s.put(t, uid, spec(uid), 201)
	s.ready(t, uid, 1)
	from := version(t, s.get(t, list))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := make(chan reply, 1)
	go func() {
		r, err := s.send(ctx, "GET", user(uid)+"?waitForGeneration=99&timeoutSeconds=30", writer, nil)
		if err != nil {
			r = reply{data: []byte(err.Error())}
		}
		waiting <- r
	}()
	select {
	case r := <-waiting:
		t.Fatalf("wait returned before delete: %d", r.status)
	case <-time.After(200 * time.Millisecond):
	}
	for range 2 {
		s.request(t, "DELETE", user(uid), writer, object{"sourceRevision": "1"}, 204)
	}
	select {
	case r := <-waiting:
		if r.status != 404 {
			t.Fatalf("waiter: %d %s", r.status, r.data)
		}
		r.problem(t, "not-found")
	case <-time.After(5 * time.Second):
		t.Fatal("deletion did not wake waiter")
	}
	s.request(t, "PUT", user(uid), writer, spec(uid), 409).problem(t, "stale-source-revision")
	s.request(t, "GET", user(uid), writer, nil, 404).problem(t, "not-found")
	body := spec(uid)
	body["sourceRevision"] = "2"
	s.put(t, uid, body, 201)
	s.request(t, "DELETE", user(uid), writer, object{"sourceRevision": "1"}, 409).problem(t, "stale-source-revision")
	if got := s.get(t, user(uid)); got.UID != uid {
		t.Fatal("lost replacement after delayed delete")
	}
	page := s.get(t, watch(from, 0))
	deleted := page.Deleted
	if len(deleted) != 1 || deleted[0].UID != uid {
		t.Fatalf("deleted: %v", deleted)
	}
	for _, b := range page.Items {
		if b.UID == uid && version(t, b) > version(t, deleted[0]) {
			return
		}
	}
	t.Fatal("missing recreation after tombstone")
}

// Distribute independent users across replicas with bounded write concurrency.
func writeUsers(ctx context.Context, servers []*service, total int) error {
	for base := 0; base < total; base += 50 {
		size := min(50, total-base)
		results := make(chan error, size)
		for offset := range size {
			i := base + offset
			go func() {
				uid := fmt.Sprintf("user-%d", i)
				r, err := servers[i%len(servers)].send(ctx, "PUT", user(uid), writer, spec(uid))
				if err == nil && r.status != 201 {
					err = fmt.Errorf("create %s: %d %s", uid, r.status, r.data)
				}
				results <- err
			}()
		}
		var failed error
		for range size {
			failed = errors.Join(failed, <-results)
		}
		if failed != nil {
			return failed
		}
	}
	return nil
}

func TestWatchResumesInOrderAcrossConcurrentWrites(t *testing.T) {
	const total = 1000
	s := start(t, 1)[0]
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	from := version(t, s.get(t, list+"?limit=1"))
	missing := map[string]bool{}
	for i := range total {
		missing[fmt.Sprintf("user-%d", i)] = true
	}
	done := make(chan error, 1)
	go func() { done <- writeUsers(ctx, []*service{s}, total) }()
	for attempt := 0; done != nil || len(missing) > 0; attempt++ {
		select {
		case err := <-done:
			check(t, err)
			done = nil
			if len(missing) == 0 {
				return
			}
		case <-ctx.Done():
			t.Fatalf("watch missed %d writers", len(missing))
		default:
		}
		// Cancel some polls in flight. Only fully received pages may advance the cursor.
		budget := 5 * time.Second
		if attempt%3 == 0 {
			budget = 10 * time.Millisecond
		}
		poll, stop := context.WithTimeout(ctx, budget)
		r, err := s.send(poll, "GET", watch(from, 2), writer, nil)
		stop()
		if errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		check(t, err)
		if r.status != http.StatusOK {
			t.Fatalf("watch: %d %s", r.status, r.data)
		}
		b := r.resource(t)
		next := version(t, b)
		if next < from {
			t.Fatalf("cursor moved backwards: %d to %d", from, next)
		}
		last := from
		for _, row := range b.Items {
			v := version(t, row)
			if v <= last || v > next {
				t.Fatalf("unexpected version %d outside (%d,%d]", v, last, next)
			}
			delete(missing, row.UID)
			last = v
		}
		from = next
	}
}

func (s *service) gauge(t *testing.T, name string) float64 {
	t.Helper()
	r := s.request(t, "GET", "/metrics", "", nil, 200)
	for line := range strings.SplitSeq(string(r.data), "\n") {
		if val, ok := strings.CutPrefix(line, name+" "); ok {
			n, err := strconv.ParseFloat(val, 64)
			check(t, err)
			return n
		}
	}
	t.Fatalf("missing metric %s", name)
	return 0
}

func TestLeaseRecoveryAfterReplicaLoss(t *testing.T) {
	for name, running := range map[string]bool{"by a replica already running": true, "by a replica started later": false} {
		t.Run(name, func(t *testing.T) {
			const uid = "recover-owner"
			launch := replicaLauncher(t)
			victim := launch(0, "PROVISIONING_FAKE_HOST_DELAY_MS=1500")
			const lease = 60 * time.Second
			started := time.Now()
			victim.put(t, uid, spec(uid), 201)
			// Only one provisioning exists. A successful host call and a held lease
			// must belong to the same unfinished attempt.
			deadline := time.Now().Add(15 * time.Second)
			for {
				metrics := victim.request(t, "GET", "/metrics", "", nil, 200)
				if strings.Contains(string(metrics.data), `provisioning_host_call_seconds_count{host="chat",operation="ensureUser",status="ok"} 1`) && victim.gauge(t, "provisioning_leases_held") == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("no successful host write during lease: %s", metrics.data)
				}
				time.Sleep(25 * time.Millisecond)
			}
			check(t, victim.crash())
			if _, err := victim.send(t.Context(), "GET", "/readyz", "", nil); err == nil {
				t.Fatal("victim still serves requests")
			}
			var seconds float64
			check(t, victim.db.QueryRow(t.Context(), "SELECT extract(epoch FROM lease_expires_at - now())::float8 FROM provisioning_work").Scan(&seconds))
			if remaining := time.Duration(seconds * float64(time.Second)); remaining > lease || remaining < lease-time.Since(started) {
				t.Fatalf("the lost replica's lease expires in %s, want %s from its last renewal", remaining, lease)
			}
			var survivor *service
			if running {
				survivor = launch(1)
				time.Sleep(500 * time.Millisecond)
				if survivor.gauge(t, "provisioning_lease_expired_total") != 0 || survivor.gauge(t, "provisioning_leases_held") != 0 {
					t.Fatal("survivor took work whose lease is still live")
				}
			}
			_, err := victim.db.Exec(t.Context(), "UPDATE provisioning_work SET lease_expires_at = now() - interval '1 second'")
			check(t, err)
			if !running {
				survivor = launch(1)
			}
			survivor.ready(t, uid, 1)
			if survivor.gauge(t, "provisioning_lease_expired_total") <= 0 {
				t.Fatal("survivor never recovered the interrupted lease")
			}
		})
	}
}
