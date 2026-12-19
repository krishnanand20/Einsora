package access_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// modelServer starts a model server on a Unix socket that answers status, and returns its socket and
// the bodies it was sent. A socket nothing listens on is a replica that can't be reached.
func modelServer(t *testing.T, status int) (string, chan string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "tr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "model.sock")
	got := make(chan string, 20)
	if status == 0 {
		return socket, got
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(w, `{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1}}`)
		} else {
			_, _ = io.WriteString(w, `{"error":{"message":"busy`+strconv.Itoa(status)+`"}}`)
		}
	}))
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	return socket, got
}

// replicaFixture is the endpoint fixture with replicas 2..n of its endpoint, each running on its own
// model server, answering status[i] (0: can't be reached); status[0] is the endpoint's own.
type replicaFixture struct {
	fixture
	ids    []uuid.UUID   // by replica number - 1
	bodies []chan string // what each was sent
	token  string
}

func newReplicaFixture(t *testing.T, endpoint domain.Workload, status ...int) replicaFixture {
	t.Helper()
	f, _ := endpointFixture(t)
	ctx := context.Background()
	rf := replicaFixture{fixture: f}
	rf.token, _, _ = apiToken(t, f, "internal")
	err := f.st.InTx(ctx, func(q store.Queries) error {
		e, err := q.GetWorkload(ctx, f.tenant, f.workload)
		if err != nil {
			return err
		}
		for i, s := range status {
			socket, got := modelServer(t, s)
			rf.bodies = append(rf.bodies, got)
			w := e
			if i == 0 {
				rf.ids = append(rf.ids, e.ID)
				f.targets[e.ID] = [2]string{socket, "token-1"}
				continue
			}
			w.ID, w.ReplicaOf, w.Replica = uuid.New(), e.ID, i+1
			w.State, w.PlacedClass, w.Fallback = endpoint.State, endpoint.PlacedClass, endpoint.Fallback
			if i == len(status)-1 && endpoint.GPUClass != "" { // the last on the class given
				w.PlacedClass = endpoint.GPUClass
			}
			if err := q.CreateWorkload(ctx, w); err != nil {
				return err
			}
			rf.ids = append(rf.ids, w.ID)
			f.targets[w.ID] = [2]string{socket, "token-" + strconv.Itoa(i+1)}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return rf
}

func (rf replicaFixture) ask(t *testing.T, id uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "http://"+rf.host(id)+"/v1/chat/completions", strings.NewReader(`{"messages":["hello"]}`))
	req.RemoteAddr = fromThisMachine
	req.Header.Set("Authorization", "Bearer "+rf.token)
	rec := httptest.NewRecorder()
	rf.proxy.ServeHTTP(rec, req)
	return rec
}

func (rf replicaFixture) counted(t *testing.T) domain.InferenceUsage {
	t.Helper()
	rf.proxy.(*access.Server).WaitForCounts()
	ctx := context.Background()
	var got []domain.InferenceUsage
	err := rf.st.InTx(ctx, func(q store.Queries) error {
		var err error
		got, err = q.InferenceUsage(ctx, rf.tenant, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		return err
	})
	if err != nil || len(got) != 1 || got[0].WorkloadID != rf.workload {
		t.Fatalf("InferenceUsage = %+v, %v; want one row, under the endpoint", got, err)
	}
	return got[0]
}

// A request goes on to the next replica when one can't be reached or answers 503, with its body
// whole, and is counted once, under the endpoint (ADR-0038).
func TestEndpointFailsOverBetweenReplicas(t *testing.T) {
	running := domain.Workload{State: domain.StateRunning, PlacedClass: "apple-silicon-32gb"}
	rf := newReplicaFixture(t, running, 0, http.StatusServiceUnavailable, http.StatusOK)
	for i := range 5 {
		rec := rf.ask(t, rf.workload)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Einsora-Replica") != "3" ||
			rec.Header().Get("X-Einsora-Compute-Class") != "apple-silicon-32gb" || rec.Header().Get("X-Einsora-Fallback") != "false" {
			t.Fatalf("request %d: %d %v; want replica 3's answer", i, rec.Code, rec.Header())
		}
		if body := <-rf.bodies[2]; body != `{"messages":["hello"]}` {
			t.Fatalf("replica 3 was sent %q; want the whole body", body)
		}
	}
	// Replica 2 answered 503 to those that tried it first, and was skipped after 3 of them.
	if n := len(rf.bodies[1]); n < 1 || n > 3 {
		t.Errorf("replica 2 was tried %d times; want between 1 and 3, then skipped", n)
	}
	if u := rf.counted(t); u.Requests != 5 || u.Errors != 0 || u.PromptTokens != 10 {
		t.Errorf("counted %+v; want 5 requests, no errors, each once", u)
	}
}

// When no replica can answer: the last one's own error is passed on; if none could be reached, a
// clean 503 with when to try again. Either is counted once, as an error.
func TestEndpointWithNoReplicaAnswering(t *testing.T) {
	running := domain.Workload{State: domain.StateRunning, PlacedClass: "apple-silicon-32gb"}
	busy := newReplicaFixture(t, running, http.StatusServiceUnavailable, http.StatusBadGateway)
	rec := busy.ask(t, busy.workload)
	if rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "busy"+strconv.Itoa(rec.Code)) || rec.Header().Get("X-Einsora-Replica") == "" {
		t.Errorf("every replica busy: %d %q; want the last one's own answer", rec.Code, rec.Body)
	}
	if u := busy.counted(t); u.Requests != 1 || u.Errors != 1 {
		t.Errorf("counted %+v; want one request, an error", u)
	}
	down := newReplicaFixture(t, running, 0, 0)
	rec = down.ask(t, down.workload)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), `"unavailable"`) {
		t.Errorf("no replica reached: %d %q, Retry-After %q; want 503 with when to try again", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}
	if u := down.counted(t); u.Requests != 1 || u.Errors != 1 {
		t.Errorf("counted %+v; want one request, an error", u)
	}
}

// Replicas on the class the endpoint asked for answer first; one on a fallback only when none of
// them can, and the answer says so.
func TestEndpointPrefersTheClassItAskedFor(t *testing.T) {
	ctx := context.Background()
	onCPU := domain.Workload{State: domain.StateRunning, PlacedClass: "cpu-16c-64g", Fallback: []string{"cpu-16c-64g"},
		GPUClass: "apple-silicon-32gb"}
	rf := newReplicaFixture(t, onCPU, http.StatusOK, http.StatusOK, http.StatusOK) // 2 on the CPU, 3 on the GPU
	err := rf.st.InTx(ctx, func(q store.Queries) error {
		// The endpoint's own fails, so replica 3 is the only one on the class asked for.
		e, err := q.GetWorkload(ctx, rf.tenant, rf.workload)
		if err != nil {
			return err
		}
		return q.UpdateWorkloadState(ctx, e.ID, e.State, domain.StateFailed, testutil.T0)
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if rec := rf.ask(t, rf.workload); rec.Code != http.StatusOK || rec.Header().Get("X-Einsora-Replica") != "3" {
			t.Fatalf("%d, replica %q; want replica 3, on the class asked for, though the endpoint's own failed",
				rec.Code, rec.Header().Get("X-Einsora-Replica"))
		}
	}
	delete(rf.targets, rf.ids[2]) // replica 3's machine goes away
	rec := rf.ask(t, rf.workload)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Einsora-Replica") != "2" ||
		rec.Header().Get("X-Einsora-Compute-Class") != "cpu-16c-64g" || rec.Header().Get("X-Einsora-Fallback") != "true" {
		t.Errorf("%d %v; want replica 2's answer, saying it's on a fallback", rec.Code, rec.Header())
	}
}

// A replica's own host isn't an endpoint: requests go to the endpoint, which says so.
func TestReplicaIsntAnEndpoint(t *testing.T) {
	rf := newReplicaFixture(t, domain.Workload{State: domain.StateRunning, PlacedClass: "apple-silicon-32gb"}, http.StatusOK, http.StatusOK)
	rec := rf.ask(t, rf.ids[1])
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), rf.workload.String()) || len(rf.bodies[1]) != 0 {
		t.Errorf("a replica's host: %d %q; want 404 naming its endpoint, and nothing sent", rec.Code, rec.Body)
	}
	other, _, _ := apiToken(t, rf.fixture, "globex")
	req := httptest.NewRequest("POST", "http://"+rf.host(rf.ids[1])+"/v1/chat/completions", strings.NewReader("{}"))
	req.RemoteAddr = fromThisMachine
	req.Header.Set("Authorization", "Bearer "+other)
	rec = httptest.NewRecorder()
	rf.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), rf.workload.String()) {
		t.Errorf("another team's request for a replica: %d %q; want a plain 404", rec.Code, rec.Body)
	}
}
