package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// Moving back from a fallback (ADR-0039), as its user asks: only what runs on a fallback, through
// its endpoint, within the limits of the class it asked for, and called off by stopping it.
func TestMoveBack(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	p := testutil.Internal
	launch := func(in service.CreateWorkloadInput) domain.Workload {
		t.Helper()
		w, err := svc.CreateWorkload(ctx, p, in)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	withFallback := func(in service.CreateWorkloadInput) service.CreateWorkloadInput {
		in.Fallback = []string{"a100-80gb"}
		return in
	}
	waitingIn := notebook("waiting", 1)
	waitingIn.GPUClass = "rtx4090-24gb"
	waiting := launch(waitingIn)
	own := launch(withFallback(notebook("own", 1)))
	drive(t, st, own.TenantID, own.ID, "l40s-48gb", domain.StateProvisioning, domain.StateRunning)
	nb := launch(withFallback(notebook("nb", 1)))
	drive(t, st, nb.TenantID, nb.ID, "a100-80gb", domain.StateProvisioning, domain.StateRunning)
	in := withFallback(replicated(3))
	e := launch(in)
	rs := replicasNow(t, svc, p, e.ID)
	drive(t, st, e.TenantID, e.ID, "a100-80gb", domain.StateProvisioning, domain.StateRunning)
	drive(t, st, e.TenantID, rs[2].ID, "l40s-48gb", domain.StateProvisioning, domain.StateRunning)
	drive(t, st, e.TenantID, rs[3].ID, "a100-80gb", domain.StateProvisioning, domain.StateRunning)

	for name, c := range map[string]struct {
		p    domain.Principal
		id   uuid.UUID
		code domain.Code
		msg  string
	}{
		"a waiting notebook":            {p, waiting.ID, domain.CodeInvalidTransition, "only a workload provisioning or running on a fallback"},
		"one on the class it asked for": {p, own.ID, domain.CodeInvalidTransition, "it already runs on the class it asked for, l40s-48gb"},
		"a replica":                     {p, rs[3].ID, domain.CodeInvalid, "move back the endpoint instead"},
		"another team's":                {testutil.Acme, nb.ID, domain.CodeNotFound, ""},
		"an unknown workload":           {p, uuid.New(), domain.CodeNotFound, ""},
	} {
		_, err := svc.MoveBack(ctx, c.p, c.id)
		if code(err) != c.code || !strings.Contains(errMessage(err), c.msg) {
			t.Errorf("moving back %s = %v; want %s, %q", name, err, c.code, c.msg)
		}
	}

	// An endpoint: each of its replicas on a fallback restarts; the one on its own class serves.
	got, err := svc.MoveBack(ctx, p, e.ID)
	if err != nil {
		t.Fatal(err)
	}
	rs = replicasNow(t, svc, p, e.ID)
	if got.State != domain.StateStopping || !got.Restarting || rs[3].State != domain.StateStopping || !rs[3].Restarting ||
		rs[2].State != domain.StateRunning || rs[2].Restarting {
		t.Errorf("after moving the endpoint back: %s/%v, replica 2 %s/%v, replica 3 %s/%v; want 1 and 3 restarting, 2 serving",
			got.State, got.Restarting, rs[2].State, rs[2].Restarting, rs[3].State, rs[3].Restarting)
	}
	evs, _ := svc.WorkloadEvents(ctx, p, rs[3].ID)
	if last := evs[len(evs)-1].Reason; !strings.Contains(last, "move back to l40s-48gb requested by") || !strings.Contains(last, "it stops on a100-80gb") {
		t.Errorf("replica 3's last event = %q; want who asked, and where it stops", last)
	}
	if _, err := svc.MoveBack(ctx, p, e.ID); code(err) != domain.CodeInvalidTransition {
		t.Errorf("moving back again = %v; want refused: nothing else runs on a fallback", err)
	}

	// Within the limits of the class it asked for: with 2 l40s-48gb allowed, and own and replica 2
	// on it, nb doesn't fit. (The endpoint and replica 3 count on a100-80gb until they start again,
	// when the controller checks again.)
	if err := st.InTx(ctx, func(q store.Queries) error {
		return q.SetQuota(ctx, domain.Quota{TenantID: e.TenantID, GPUClass: "l40s-48gb", MaxGPUs: 2})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MoveBack(ctx, p, nb.ID); code(err) != domain.CodeQuotaExceeded {
		t.Errorf("moving back past the limit = %v; want quota exceeded", err)
	}
	if _, err := svc.StopWorkload(ctx, p, own.ID); err != nil {
		t.Fatal(err)
	}
	drive(t, st, own.TenantID, own.ID, "", domain.StateStopped)
	moved, err := svc.MoveBack(ctx, p, nb.ID)
	if err != nil || moved.State != domain.StateStopping || !moved.Restarting {
		t.Fatalf("moving nb back = %+v, %v", moved, err)
	}
	if _, err := svc.MoveBack(ctx, p, nb.ID); !strings.Contains(errMessage(err), "it's already moving back") {
		t.Errorf("moving back twice = %v; want refused, saying so", err)
	}
	// Stopping calls it off: it stops, and stays stopped.
	stopped, err := svc.StopWorkload(ctx, p, nb.ID)
	if err != nil || stopped.State != domain.StateStopping || stopped.Restarting {
		t.Errorf("stopping one moving back = %+v, %v; want it stopping, no longer restarting", stopped, err)
	}
	evs, _ = svc.WorkloadEvents(ctx, p, nb.ID)
	if last := evs[len(evs)-1].Reason; !strings.Contains(last, "it won't start again to move back") {
		t.Errorf("nb's last event = %q; want the restart called off", last)
	}
}

// A replica taking another's place isn't counted until that's done, so scaling means what it
// says; and removing a replica removes the one taking its place.
func TestScalingCountsWhatWasAskedFor(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	p := testutil.Internal
	in := replicated(2)
	in.Fallback = []string{"a100-80gb"}
	e, err := svc.CreateWorkload(ctx, p, in)
	if err != nil {
		t.Fatal(err)
	}
	rs := replicasNow(t, svc, p, e.ID)
	drive(t, st, e.TenantID, e.ID, "l40s-48gb", domain.StateProvisioning, domain.StateRunning)
	drive(t, st, e.TenantID, rs[2].ID, "a100-80gb", domain.StateProvisioning, domain.StateRunning)
	// The controller adds replica 3 to take replica 2's place.
	if err := st.InTx(ctx, func(q store.Queries) error {
		self, err := q.GetWorkload(ctx, e.TenantID, e.ID)
		if err != nil {
			return err
		}
		return service.CreateReplica(ctx, q, service.NewReplacement(self, 3, rs[2].ID, testutil.T0), "test", testutil.T0)
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := svc.GetWorkload(ctx, p, e.ID); got.Replicas != 2 {
		t.Errorf("the endpoint counts %d replicas while 3 takes 2's place; want 2", got.Replicas)
	}
	if list, _ := svc.ListWorkloads(ctx, p, false); list[0].Replicas != 2 {
		t.Errorf("listed with %d replicas; want 2", list[0].Replicas)
	}
	got, err := svc.ScaleEndpoint(ctx, p, e.ID, 3)
	rs = replicasNow(t, svc, p, e.ID)
	if err != nil || got.Replicas != 3 || rs[4].State != domain.StatePending {
		t.Fatalf("scale to 3 = %d, %v; replicas %v; want 4 added", got.Replicas, err, states(rs))
	}
	// 4 is waiting and 2 runs on a fallback: both go, and 3 with 2.
	got, err = svc.ScaleEndpoint(ctx, p, e.ID, 1)
	rs = replicasNow(t, svc, p, e.ID)
	if err != nil || got.Replicas != 1 || rs[2].State != domain.StateDeleting || rs[3].State != domain.StateDeleting ||
		rs[4].State != domain.StateDeleting {
		t.Fatalf("scale to 1 = %d, %v; replicas %v; want all three removed", got.Replicas, err, states(rs))
	}
	evs, _ := svc.WorkloadEvents(ctx, p, rs[3].ID)
	if last := evs[len(evs)-1].Reason; !strings.Contains(last, "removed with replica 2, whose place it was taking") {
		t.Errorf("replica 3's last event = %q; want why it went", last)
	}
}

func errMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
