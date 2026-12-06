package access

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// slowStore is a store whose transactions take a while, and whose first failures fail, or every one
// if always.
type slowStore struct {
	store.Store
	delay    time.Duration
	failures atomic.Int64
	always   bool
	poison   uuid.UUID // a workload whose counts can never be written
	txs      atomic.Int64
}

func (s *slowStore) InTx(ctx context.Context, fn func(store.Queries) error) error {
	s.txs.Add(1)
	time.Sleep(s.delay)
	if s.always || s.failures.Add(-1) >= 0 {
		return errors.New("database is locked")
	}
	return s.Store.InTx(ctx, func(q store.Queries) error { return fn(poisoned{q, s.poison}) })
}

type poisoned struct {
	store.Queries
	workload uuid.UUID
}

func (q poisoned) AddInferenceUsage(ctx context.Context, u domain.InferenceUsage) error {
	if u.WorkloadID == q.workload {
		return errors.New("FOREIGN KEY constraint failed")
	}
	return q.Queries.AddInferenceUsage(ctx, u)
}

type countsFixture struct {
	st       *slowStore
	srv      *Server
	logs     *bytes.Buffer
	endpoint domain.Workload
	user     uuid.UUID
}

func newCountsFixture(t *testing.T, delay time.Duration, failures int64) countsFixture {
	t.Helper()
	ctx := context.Background()
	f := countsFixture{st: &slowStore{Store: testutil.SeededStore(t), delay: delay}, logs: &bytes.Buffer{}, user: uuid.New()}
	err := f.st.Store.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "internal")
		if err != nil {
			return err
		}
		f.endpoint = domain.Workload{ID: uuid.New(), TenantID: tn.ID, Name: "model", Kind: domain.KindEndpoint, State: domain.StateRunning,
			ImageID: "openai-endpoint", GPUClass: "cpu-2c-8g", GPUCount: 1, CreatedBy: "t", Region: domain.RegionLocal,
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0}
		return q.CreateWorkload(ctx, f.endpoint)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.st.failures.Store(failures)
	f.st.always = failures < 0
	var mu sync.Mutex
	f.srv = New(f.st, nil, slog.New(slog.NewTextHandler(lockedWriter{&mu, f.logs}, nil)), nil)
	f.srv.countRetry = time.Millisecond
	return f
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (f countsFixture) counted(t *testing.T) domain.InferenceUsage {
	t.Helper()
	ctx := context.Background()
	var sum domain.InferenceUsage
	err := f.st.Store.InTx(ctx, func(q store.Queries) error {
		rows, err := q.InferenceUsage(ctx, f.endpoint.TenantID, time.Now().Add(-2*time.Hour), time.Now().Add(2*time.Hour))
		for _, u := range rows {
			sum.Requests += u.Requests
			sum.Errors += u.Errors
			sum.PromptTokens += u.PromptTokens
			sum.CompletionTokens += u.CompletionTokens
			sum.Limited += u.Limited
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func (f countsFixture) principal(key uuid.UUID) domain.Principal {
	return domain.Principal{Via: domain.AuthEndpointKey, KeyID: key, UserID: f.user}
}

// Requests ending all at once are counted exactly, in a few writes rather than one each.
func TestCountsAreWrittenTogether(t *testing.T) {
	f := newCountsFixture(t, time.Millisecond, 0)
	keys := []uuid.UUID{uuid.New(), uuid.New()}
	var wg sync.WaitGroup
	for i := range 2000 {
		wg.Go(func() {
			if i%10 == 0 {
				f.srv.recordLimited(f.principal(keys[i%2]), f.endpoint)
				return
			}
			f.srv.recordInference(f.principal(keys[i%2]), f.endpoint, 200, &tokenUsage{PromptTokens: 3, CompletionTokens: 4}, endedWhole)
		})
	}
	wg.Wait()
	f.srv.WaitForCounts()
	if got := f.counted(t); got.Requests != 1800 || got.Limited != 200 || got.PromptTokens != 3*1800 || got.CompletionTokens != 4*1800 {
		t.Errorf("counted %+v; want 1800 requests with their tokens, and 200 limited\n%s", got, f.logs)
	}
	if n := f.st.txs.Load(); n >= 200 {
		t.Errorf("%d writes for 2000 requests; want them written together", n)
	}
}

// A write that fails is tried again, with what was counted meanwhile: nothing is lost.
func TestCountsSurviveFailedWrites(t *testing.T) {
	f := newCountsFixture(t, 0, 2)
	key := uuid.New()
	for range 10 {
		f.srv.recordInference(f.principal(key), f.endpoint, 200, nil, endedWhole)
	}
	f.srv.WaitForCounts()
	if got := f.counted(t); got.Requests != 10 {
		t.Errorf("counted %d requests after two failed writes; want 10", got.Requests)
	}
	if !strings.Contains(f.logs.String(), "trying again") {
		t.Errorf("the failed writes weren't logged:\n%s", f.logs)
	}
}

// A database that keeps failing doesn't hold up shutdown: after a few tries, the counts are logged,
// with how many, and dropped.
func TestCountsGiveUpLoudly(t *testing.T) {
	f := newCountsFixture(t, 0, -1)
	for range 5 {
		f.srv.recordInference(f.principal(uuid.New()), f.endpoint, 200, nil, endedWhole)
	}
	done := make(chan struct{})
	go func() { f.srv.WaitForCounts(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for counts never ended with the database failing")
	}
	if n := strings.Count(f.logs.String(), `msg="model requests not counted" `); n != 5 {
		t.Errorf("%d counts logged as dropped; want 5:\n%s", n, f.logs)
	}
	if n := f.st.txs.Load(); n != countAttempts-1+5 {
		t.Errorf("%d writes tried; want %d together, then each of the 5 on its own", n, countAttempts-1)
	}
}

// A count that can never be written costs only itself: the last try writes each on its own.
func TestCountsLoseOnlyTheOneThatCantBeWritten(t *testing.T) {
	f := newCountsFixture(t, 0, 0)
	bad := f.endpoint
	bad.ID = uuid.New()
	f.st.poison = bad.ID
	f.srv.counts.mu.Lock() // all in one write
	f.srv.counts.add(domain.InferenceUsage{TenantID: bad.TenantID, WorkloadID: bad.ID, Via: domain.AuthEndpointKey, CredentialID: uuid.New(), Requests: 1})
	for range 3 {
		f.srv.counts.add(domain.InferenceUsage{TenantID: f.endpoint.TenantID, WorkloadID: f.endpoint.ID, PeriodStart: time.Now().UTC().Truncate(time.Hour),
			Via: domain.AuthEndpointKey, CredentialID: uuid.New(), Requests: 2})
	}
	f.srv.counts.mu.Unlock()
	f.srv.recordInference(f.principal(uuid.New()), f.endpoint, 200, nil, endedWhole)
	f.srv.WaitForCounts()
	if got := f.counted(t); got.Requests != 7 {
		t.Errorf("counted %d requests; want the 7 that could be written\n%s", got.Requests, f.logs)
	}
	if n := strings.Count(f.logs.String(), `msg="model requests not counted" `); n != 1 || !strings.Contains(f.logs.String(), bad.ID.String()) {
		t.Errorf("want the one count that couldn't be written logged, alone:\n%s", f.logs)
	}
}

// A count for an endpoint that's gone is skipped, without the others written with it.
func TestCountsSkipAnEndpointThatsGone(t *testing.T) {
	f := newCountsFixture(t, 0, 0)
	gone := f.endpoint
	gone.ID = uuid.New()
	f.srv.counts.mu.Lock() // both in one write
	f.srv.counts.add(domain.InferenceUsage{TenantID: gone.TenantID, WorkloadID: gone.ID, Via: domain.AuthEndpointKey, CredentialID: uuid.New(), Requests: 1})
	f.srv.counts.mu.Unlock()
	f.srv.recordInference(f.principal(uuid.New()), f.endpoint, 200, nil, endedWhole)
	f.srv.WaitForCounts()
	if got := f.counted(t); got.Requests != 1 {
		t.Errorf("counted %d requests; want the existing endpoint's 1", got.Requests)
	}
	if !strings.Contains(f.logs.String(), "their endpoint is gone") {
		t.Errorf("the skipped count wasn't logged:\n%s", f.logs)
	}
}
