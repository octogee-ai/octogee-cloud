package hosts

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

var errKeyTransport = errors.New("connection reset while registering the key")

type fakeKeyGitea struct {
	t          *testing.T
	keys       []giteaPublicKey
	nextID     int64
	register   func(key giteaPublicKey) (int, error)
	deleteFail map[int64]int
	posted     []giteaPublicKey
}

func newSSHKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func (f *fakeKeyGitea) add(key giteaPublicKey) {
	f.nextID++
	key.ID = f.nextID
	f.keys = append(f.keys, key)
}

func (f *fakeKeyGitea) holds(title, key string) bool {
	for _, k := range f.keys {
		if k.Title == title && publicKeysMatch(k.Key, key) {
			return true
		}
	}
	return false
}

func (f *fakeKeyGitea) roundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	switch {
	case r.Method == http.MethodPost && path == "/admin/users":
		rec.WriteHeader(http.StatusUnprocessableEntity)
	case r.Method == http.MethodGet && path == "/users/ws-alice/keys":
		raw, _ := json.Marshal(f.keys)
		_, _ = rec.Write(raw)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/admin/users/ws-alice/keys/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(path, "/admin/users/ws-alice/keys/"), 10, 64)
		if status := f.deleteFail[id]; status != 0 {
			rec.WriteHeader(status)
			break
		}
		for i, k := range f.keys {
			if k.ID == id {
				f.keys = append(f.keys[:i], f.keys[i+1:]...)
				break
			}
		}
		rec.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/admin/users/ws-alice/keys":
		var key giteaPublicKey
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &key)
		f.posted = append(f.posted, key)
		status, err := f.register(key)
		if err != nil {
			return nil, err
		}
		rec.WriteHeader(status)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, path)
		rec.WriteHeader(http.StatusTeapot)
	}
	resp := rec.Result()
	resp.Body = io.NopCloser(bytes.NewReader(rec.Body.Bytes()))
	return resp, nil
}

func (f *fakeKeyGitea) registerKey(pubKey string) error {
	f.t.Helper()
	f.t.Setenv("PLACEHOLDER_EMAIL_DOMAIN", "users.example.test")
	gitea, err := NewGiteaGitHost(GitHostConfig{
		APIBaseURL: "https://git.example/api/v1",
		Token:      func() string { return "admin-token" },
		HTTPClient: &http.Client{Transport: roundTripFunc(f.roundTrip)},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return gitea.RegisterKey(f.t.Context(), "alice", pubKey, "gw-1/pod-1", true)
}

func (f *fakeKeyGitea) predecessorReposts() int {
	reposts := 0
	for _, key := range f.posted {
		if key.Title != BuildGatewayKeyTitle("gw-1/pod-1") {
			reposts++
		}
	}
	return reposts
}

func keyTransferFixture(t *testing.T) (*fakeKeyGitea, string, giteaPublicKey) {
	t.Helper()
	requested := newSSHKey(t)
	fake := &fakeKeyGitea{t: t, deleteFail: map[int64]int{}}
	predecessor := giteaPublicKey{Title: BuildGatewayKeyTitle("gw-1/pod-0"), Key: requested}
	fake.add(predecessor)
	return fake, requested, fake.keys[0]
}

func restoring(fake *fakeKeyGitea, requestedTitle string, onRestore func(giteaPublicKey) (int, error)) func(giteaPublicKey) (int, error) {
	return func(key giteaPublicKey) (int, error) {
		if key.Title == requestedTitle {
			return 0, errKeyTransport
		}
		return onRestore(key)
	}
}

func TestRegisterKeyKeepsANewKeyThatLandedDespiteATransportError(t *testing.T) {
	fake, requested, _ := keyTransferFixture(t)
	title := BuildGatewayKeyTitle("gw-1/pod-1")
	fake.register = func(key giteaPublicKey) (int, error) {
		fake.add(key)
		if key.Title == title {
			return 0, errKeyTransport
		}
		return http.StatusCreated, nil
	}
	if err := fake.registerKey(requested); err != nil {
		t.Fatalf("RegisterKey: %v", err)
	}
	if reposts := fake.predecessorReposts(); reposts != 0 || !fake.holds(title, requested) {
		t.Fatalf("restored %d predecessor keys over a registered key: %+v", reposts, fake.keys)
	}
}

func TestRegisterKeyRestoresPredecessorsWhenTheNewKeyIsAbsent(t *testing.T) {
	fake, requested, predecessor := keyTransferFixture(t)
	fake.register = restoring(fake, BuildGatewayKeyTitle("gw-1/pod-1"), func(key giteaPublicKey) (int, error) {
		fake.add(key)
		return http.StatusCreated, nil
	})
	err := fake.registerKey(requested)
	if !errors.Is(err, errKeyTransport) || strings.Contains(err.Error(), "restoration failed") {
		t.Fatalf("RegisterKey: %v", err)
	}
	if !fake.holds(predecessor.Title, predecessor.Key) {
		t.Fatalf("predecessor not restored: %+v", fake.keys)
	}
}

func TestRegisterKeyAcceptsARestoreThatFindsThePredecessorPresent(t *testing.T) {
	fake, requested, _ := keyTransferFixture(t)
	fake.register = restoring(fake, BuildGatewayKeyTitle("gw-1/pod-1"), func(key giteaPublicKey) (int, error) {
		fake.add(key)
		return http.StatusUnprocessableEntity, nil
	})
	err := fake.registerKey(requested)
	if !errors.Is(err, errKeyTransport) || strings.Contains(err.Error(), "restoration failed") {
		t.Fatalf("RegisterKey: %v", err)
	}
}

func TestRegisterKeyReportsAFailedRestoreWithTheTransferError(t *testing.T) {
	for name, onRestore := range map[string]func(giteaPublicKey) (int, error){
		"refused":        func(giteaPublicKey) (int, error) { return http.StatusInternalServerError, nil },
		"transport":      func(giteaPublicKey) (int, error) { return 0, fmt.Errorf("connection reset while restoring") },
		"422 not stored": func(giteaPublicKey) (int, error) { return http.StatusUnprocessableEntity, nil },
	} {
		t.Run(name, func(t *testing.T) {
			fake, requested, _ := keyTransferFixture(t)
			fake.register = restoring(fake, BuildGatewayKeyTitle("gw-1/pod-1"), onRestore)
			err := fake.registerKey(requested)
			if !errors.Is(err, errKeyTransport) || !strings.Contains(err.Error(), "predecessor key restoration failed") {
				t.Fatalf("RegisterKey: %v", err)
			}
		})
	}
}

func TestRegisterKeyRestoresWhatItRemovedWhenALaterDeleteFails(t *testing.T) {
	fake, requested, first := keyTransferFixture(t)
	fake.add(giteaPublicKey{Title: BuildGatewayKeyTitle("gw-1/pod-1"), Key: newSSHKey(t)})
	fake.deleteFail[fake.keys[1].ID] = http.StatusInternalServerError
	fake.register = func(key giteaPublicKey) (int, error) {
		fake.add(key)
		return http.StatusCreated, nil
	}
	err := fake.registerKey(requested)
	if err == nil || !strings.Contains(err.Error(), "delete-key") {
		t.Fatalf("RegisterKey: %v", err)
	}
	if !fake.holds(first.Title, first.Key) {
		t.Fatalf("removed predecessor not restored: %+v", fake.keys)
	}
}
