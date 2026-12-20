package loadtest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/devseed"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/store/pgstore"
	"github.com/krishnanand20/einsora/controlplane/internal/store/sqlitestore"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// loadOnly skips a load test unless EINSORA_LOAD=1.
func loadOnly(t *testing.T) {
	t.Helper()
	if os.Getenv("EINSORA_LOAD") != "1" {
		t.Skip("a load test: run it with EINSORA_LOAD=1 (make load-test)")
	}
}

// phase is how long each phase of a load test runs: EINSORA_LOAD_SECONDS, 10 by default.
func phase() time.Duration {
	if n, err := strconv.Atoi(os.Getenv("EINSORA_LOAD_SECONDS")); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 10 * time.Second
}

// openStore opens a new database with the dev tenants: SQLite on disk, the Solo and Lab store, or
// with EINSORA_LOAD_STORE=postgres, a new schema in EINSORA_TEST_DATABASE_URL (make load-test-pg),
// the store for a larger Lab (ADR-0043).
func openStore(t *testing.T) store.Store {
	t.Helper()
	ctx := context.Background()
	var st store.Store
	var err error
	kind := os.Getenv("EINSORA_LOAD_STORE")
	switch kind {
	case "", "sqlite":
		kind = "sqlite"
		st, err = sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "einsora.db"))
	case "postgres":
		if os.Getenv("EINSORA_TEST_DATABASE_URL") == "" {
			t.Fatal("EINSORA_LOAD_STORE=postgres needs EINSORA_TEST_DATABASE_URL (make load-test-pg)")
		}
		url := testutil.PostgresURL(t)
		if _, err = pgstore.Migrate(ctx, url, true); err == nil {
			st, err = pgstore.Open(ctx, url)
		}
	default:
		t.Fatalf("EINSORA_LOAD_STORE=%q: sqlite or postgres", kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	t.Logf("store: %s", kind)
	if err := devseed.Seed(ctx, st, testutil.Catalog(t), testutil.T0); err != nil {
		t.Fatal(err)
	}
	return st
}

// result is what one phase measured.
type result struct {
	name      string
	clients   int
	elapsed   time.Duration
	latencies []time.Duration
	statuses  map[int]int
	errors    int
	firstErr  error
}

// hammer runs clients that each send requests one after another for d, and measures every request.
// Requests run to their end, even past d, so what the server counted is what the clients saw.
func hammer(name string, clients int, d time.Duration, do func(client int) (status int, err error)) result {
	r := result{name: name, clients: clients, statuses: map[int]int{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(d)
	for c := range clients {
		wg.Go(func() {
			var latencies []time.Duration
			statuses := map[int]int{}
			errors := 0
			var first error
			for time.Now().Before(deadline) {
				began := time.Now()
				status, err := do(c)
				latencies = append(latencies, time.Since(began))
				if err != nil {
					errors++
					if first == nil {
						first = err
					}
					continue
				}
				statuses[status]++
			}
			mu.Lock()
			defer mu.Unlock()
			r.latencies = append(r.latencies, latencies...)
			for s, n := range statuses {
				r.statuses[s] += n
			}
			r.errors += errors
			if r.firstErr == nil {
				r.firstErr = first
			}
		})
	}
	wg.Wait()
	r.elapsed = time.Since(start)
	return r
}

func (r result) count(status int) int { return r.statuses[status] }

func (r result) total() int { return len(r.latencies) }

func (r result) percentile(p float64) time.Duration {
	if len(r.latencies) == 0 {
		return 0
	}
	sorted := slices.Clone(r.latencies)
	slices.Sort(sorted)
	return sorted[min(len(sorted)-1, int(p*float64(len(sorted))))]
}

// log reports the phase in one line.
func (r result) log(t *testing.T) {
	t.Helper()
	t.Logf("%-46s %4d clients %8d requests %8.0f/s  p50 %-9v p95 %-9v p99 %-9v max %-9v statuses %v errors %d",
		r.name, r.clients, r.total(), float64(r.total())/r.elapsed.Seconds(), round(r.percentile(0.50)),
		round(r.percentile(0.95)), round(r.percentile(0.99)), round(r.percentile(1)), r.statuses, r.errors)
}

func round(d time.Duration) time.Duration {
	switch {
	case d > 10*time.Millisecond:
		return d.Round(time.Millisecond)
	case d > 10*time.Microsecond:
		return d.Round(time.Microsecond)
	}
	return d
}

// only fails the test unless every request got one of statuses.
func (r result) only(t *testing.T, statuses ...int) {
	t.Helper()
	if r.errors > 0 {
		t.Errorf("%s: %d requests failed, the first with: %v", r.name, r.errors, r.firstErr)
	}
	for s, n := range r.statuses {
		if !slices.Contains(statuses, s) {
			t.Errorf("%s: %d requests answered %d; want only %v", r.name, n, s, statuses)
		}
	}
	if r.total() == 0 {
		t.Errorf("%s: no requests", r.name)
	}
}

// settles fails the test unless the goroutines started since before end within a few seconds.
func settles(t *testing.T, before int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		now := runtime.NumGoroutine()
		if now <= before+5 {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Errorf("goroutines: %d before the load, %d after it ended; the rest:\n%s", before, now, buf[:runtime.Stack(buf, true)])
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
