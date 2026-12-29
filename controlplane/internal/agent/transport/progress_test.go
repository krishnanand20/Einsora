package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// An agent says how far a start has come only to a control plane that takes it: one from before
// ADR-0049 refuses requests with a field it doesn't know. It finds out from the last answer, so either
// side can be updated, or put back, first.
func TestProgressIsSentOnlyToAControlPlaneThatTakesIt(t *testing.T) {
	ca := newAuthority(t)
	var got []int64
	backend := &stubBackend{syncFn: func(_ context.Context, _ uuid.UUID, req protocol.SyncRequest) (protocol.SyncResponse, error) {
		got = append(got, req.Statuses[0].Progress)
		return protocol.SyncResponse{Generation: 1}, nil
	}}
	current := testHandler(t, backend, allow)
	refused, before := 0, false
	// before is a control plane from before the field: it refuses it, and doesn't say it takes it.
	server := ca.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !before {
			current.ServeHTTP(w, r)
			return
		}
		var req struct {
			Statuses []map[string]any `json:"statuses"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if _, sent := req.Statuses[0]["progress"]; sent {
			refused++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid","message":"invalid request"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"generation":1,"workloads":[]}`))
	}))
	conn, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	statuses := []protocol.Status{{ID: uuid.New(), Attempt: 1, State: protocol.StateProgressing, Code: protocol.CodeFetchingModel, Progress: 7}}
	sync := func() error {
		_, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version, Statuses: statuses})
		return err
	}

	before = true
	for range 2 {
		if err := sync(); err != nil {
			t.Fatalf("an older control plane: %v", err)
		}
	}
	before = false // it's updated
	for range 3 {
		if err := sync(); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 3 || got[0] != 0 || got[1] != 7 || got[2] != 7 {
		t.Errorf("an updated control plane got %v; want 0, before it said it takes it, then 7 and 7", got)
	}
	before = true // it's put back: one sync is refused, and the next isn't
	if err := sync(); err == nil {
		t.Error("the test's older control plane took a field it doesn't know")
	}
	for range 2 {
		if err := sync(); err != nil {
			t.Fatalf("after it was put back: %v", err)
		}
	}
	if refused != 1 {
		t.Errorf("%d syncs were refused, want 1", refused)
	}
	if statuses[0].Progress != 7 {
		t.Error("the agent's own statuses were changed")
	}
}
