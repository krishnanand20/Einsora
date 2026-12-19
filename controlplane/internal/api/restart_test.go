package api_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// A replica restarting on its own (ADR-0040) says so in its view and its export: how many restarts
// in a row, and when it starts again.
func TestRestartOnItsOwnIsShown(t *testing.T) {
	ctx := context.Background()
	st := testutil.SeededStore(t)
	h := api.New(service.New(st, testutil.Catalog(t), nil), auth.Dev{}, slog.New(slog.DiscardHandler), st.Ping).Handler()
	_, created := call(t, h, "POST", "/v1/workloads", "acme", endpointBody)
	id := uuid.MustParse(created["id"].(string))
	at := time.Date(2026, 3, 1, 10, 0, 20, 0, time.UTC)
	if err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "acme")
		if err != nil {
			return err
		}
		if err := q.UpdateWorkloadState(ctx, id, domain.StatePending, domain.StateFailed, at); err != nil {
			return err
		}
		return q.SetRestart(ctx, tn.ID, id, domain.StateFailed, 2, at)
	}); err != nil {
		t.Fatal(err)
	}
	_, view := call(t, h, "GET", "/v1/workloads/"+id.String(), "acme", "")
	if view["restarts"] != float64(2) || view["restart_at"] != "2026-03-01T10:00:20Z" {
		t.Errorf("view = %v; want restarts 2 and restart_at", view)
	}
	_, export := call(t, h, "GET", "/v1/workloads/"+id.String()+"/export", "acme", "")
	if w, _ := export["workload"].(map[string]any); w["restarts"] != float64(2) || w["restart_at"] != "2026-03-01T10:00:20Z" {
		t.Errorf("export's workload = %v; want restarts 2 and restart_at", export["workload"])
	}
	if code, _ := call(t, h, "GET", "/v1/workloads/"+id.String(), "globex", ""); code != http.StatusNotFound {
		t.Errorf("another team reading it: %d; want 404", code)
	}
	// Another team can't call its restart off either.
	if code, _ := call(t, h, "POST", "/v1/workloads/"+id.String()+"/stop", "globex", ""); code != http.StatusNotFound {
		t.Errorf("another team stopping it: %d; want 404", code)
	}
	if _, view := call(t, h, "GET", "/v1/workloads/"+id.String(), "acme", ""); view["restart_at"] != "2026-03-01T10:00:20Z" {
		t.Errorf("after another team tried to stop it: %v; want its restart still scheduled", view)
	}
	// Its own team can.
	if code, view := call(t, h, "POST", "/v1/workloads/"+id.String()+"/stop", "acme", ""); code != http.StatusAccepted || view["restart_at"] != nil {
		t.Errorf("stopping it: %d %v; want its restart called off", code, view)
	}
}
