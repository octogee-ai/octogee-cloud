package ws

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
)

func serveWS(tb testing.TB, onConn func(*Conn)) string {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, AcceptOptions{})
		if err != nil {
			return
		}
		go onConn(c)
	})}
	go func() { _ = srv.Serve(ln) }()
	tb.Cleanup(func() { _ = srv.Close() })
	return "ws://" + ln.Addr().String() + "/"
}

type countingConn struct {
	net.Conn
	reads, writes *atomic.Int64
}

func (c countingConn) Read(p []byte) (int, error) {
	c.reads.Add(1)
	return c.Conn.Read(p)
}

func (c countingConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

type relayCounters struct {
	upstreamReads, upstreamWrites atomic.Int64
}

func startRelay(tb testing.TB) (string, *relayCounters) {
	tb.Helper()
	upstream := serveWS(tb, func(c *Conn) {
		defer c.Terminate()
		for {
			op, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteMessage(op, data); err != nil {
				return
			}
		}
	})
	counters := &relayCounters{}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return countingConn{Conn: c, reads: &counters.upstreamReads, writes: &counters.upstreamWrites}, nil
	}
	return serveWS(tb, func(browser *Conn) {
		up, _, err := Dial(context.Background(), upstream, DialOptions{DialContext: dial})
		if err != nil {
			browser.Terminate()
			return
		}
		Bridge(browser, up)
	}), counters
}

func BenchmarkRelayOpenSessionHeap(b *testing.B) {
	relay, _ := startRelay(b)
	const sessions = 200
	ping := []byte("ping")
	for range b.N {
		b.StopTimer()
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		b.StartTimer()
		clients := make([]*Conn, 0, sessions)
		for range sessions {
			c, _, err := Dial(context.Background(), relay, DialOptions{})
			if err != nil {
				b.Fatal(err)
			}
			if err := c.WriteBinary(ping); err != nil {
				b.Fatal(err)
			}
			if _, _, err := c.ReadMessage(); err != nil {
				b.Fatal(err)
			}
			clients = append(clients, c)
		}
		b.StopTimer()
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc)/sessions, "heap-B/session")
		for _, c := range clients {
			c.Terminate()
		}
		b.StartTimer()
	}
}

func BenchmarkRelayRoundTrip(b *testing.B) {
	for _, size := range []int{64, 1024, 16 * 1024, 256 * 1024, 1<<20 - 16} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			relay, counters := startRelay(b)
			c, _, err := Dial(context.Background(), relay, DialOptions{})
			if err != nil {
				b.Fatal(err)
			}
			defer c.Terminate()
			payload := bytes.Repeat([]byte{'x'}, size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			reads, writes := counters.upstreamReads.Load(), counters.upstreamWrites.Load()
			for range b.N {
				if err := c.WriteBinary(payload); err != nil {
					b.Fatal(err)
				}
				if _, got, err := c.ReadMessage(); err != nil || len(got) != size {
					b.Fatalf("echo: %d bytes, %v", len(got), err)
				}
			}
			b.ReportMetric(float64(counters.upstreamReads.Load()-reads)/float64(b.N), "upstream-reads/op")
			b.ReportMetric(float64(counters.upstreamWrites.Load()-writes)/float64(b.N), "upstream-writes/op")
		})
	}
}
