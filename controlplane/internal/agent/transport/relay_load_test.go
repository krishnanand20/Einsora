package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The relay under load (ADR-0035), over real mutual TLS: many requests at once, each its own stream;
// more connections open at once than a machine's 256, which wait their turn rather than fail; and a
// large transfer both ways. Run with EINSORA_LOAD=1 (make load-test).
func TestLoadRelay(t *testing.T) {
	if os.Getenv("EINSORA_LOAD") != "1" {
		t.Skip("a load test: run it with EINSORA_LOAD=1 (make load-test)")
	}
	f := newRelayFixture(t)
	relay := f.next(t)
	ctx := context.Background()

	// Requests, each over a new stream, as the access proxy sends them.
	const clients = 64
	var mu sync.Mutex
	var latencies []time.Duration
	var failed atomic.Int64
	var first atomic.Value
	phase := 10 * time.Second
	if n, err := strconv.Atoi(os.Getenv("EINSORA_LOAD_SECONDS")); err == nil && n > 0 {
		phase = time.Duration(n) * time.Second
	}
	deadline := time.Now().Add(phase)
	start := time.Now()
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return relay.Dial(ctx, f.web) }}}
			var mine []time.Duration
			for time.Now().Before(deadline) {
				began := time.Now()
				resp, err := client.Get("http://localhost/api/status")
				if err == nil {
					_, err = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if err == nil && resp.StatusCode != http.StatusOK {
						err = io.ErrUnexpectedEOF
					}
				}
				if err != nil {
					failed.Add(1)
					first.CompareAndSwap(nil, err)
					continue
				}
				mine = append(mine, time.Since(began))
			}
			mu.Lock()
			latencies = append(latencies, mine...)
			mu.Unlock()
		})
	}
	wg.Wait()
	slices.Sort(latencies)
	if len(latencies) == 0 {
		t.Fatal("no requests through the relay")
	}
	pct := func(p float64) time.Duration { return latencies[min(len(latencies)-1, int(p*float64(len(latencies))))] }
	t.Logf("relay: requests, a stream each        %d clients %7d requests %7.0f/s  p50 %v  p95 %v  p99 %v  max %v  failed %d",
		clients, len(latencies), float64(len(latencies))/time.Since(start).Seconds(), pct(0.5), pct(0.95), pct(0.99), pct(1), failed.Load())
	if n := failed.Load(); n > 0 {
		t.Errorf("%d requests through the relay failed, the first with: %v", n, first.Load())
	}

	// More connections at once than a machine's streams: the rest wait, and none fails.
	const open = 300
	payload := make([]byte, 16<<10)
	_, _ = rand.Read(payload)
	start = time.Now()
	var echoFailed atomic.Int64
	var firstEcho atomic.Value
	for range open {
		wg.Go(func() {
			dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			c, err := relay.Dial(dialCtx, f.echo)
			if err == nil {
				defer func() { _ = c.Close() }()
				go func() { _, _ = c.Write(payload) }()
				got := make([]byte, len(payload))
				if _, err = io.ReadFull(c, got); err == nil && !bytes.Equal(got, payload) {
					err = io.ErrUnexpectedEOF
				}
				time.Sleep(200 * time.Millisecond) // held open, as a notebook's kernel connection is
			}
			if err != nil {
				echoFailed.Add(1)
				firstEcho.CompareAndSwap(nil, err)
			}
		})
	}
	wg.Wait()
	t.Logf("relay: %d connections open at once     in %v, failed %d", open, time.Since(start).Round(time.Millisecond), echoFailed.Load())
	if n := echoFailed.Load(); n > 0 {
		t.Errorf("%d of %d connections at once failed, the first with: %v", n, open, firstEcho.Load())
	}

	// A large transfer, both ways at once.
	const size = 64 << 20
	c, err := relay.Dial(ctx, f.echo)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	go func() {
		chunk := make([]byte, 256<<10)
		for sent := 0; sent < size; sent += len(chunk) {
			if _, err := c.Write(chunk); err != nil {
				return
			}
		}
	}()
	n, err := io.CopyN(io.Discard, c, size)
	elapsed := time.Since(start)
	_ = c.Close()
	if err != nil || n != size {
		t.Fatalf("a large transfer: %d of %d bytes: %v", n, size, err)
	}
	t.Logf("relay: one stream, 64 MiB each way      in %v, %.0f MiB/s", elapsed.Round(time.Millisecond), float64(size>>20)/elapsed.Seconds())
}
