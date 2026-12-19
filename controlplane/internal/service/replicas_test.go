package service_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func replicated(n int) service.CreateWorkloadInput {
	in := endpoint("hf://Qwen/Qwen2.5-0.5B-Instruct")
	in.Replicas = n
	return in
}

// drive takes workload id through states as the controller would, placed on class first.
func drive(t *testing.T, st store.Store, tenant, id uuid.UUID, class string, states ...domain.State) {
	t.Helper()
	ctx := context.Background()
	err := st.InTx(ctx, func(q store.Queries) error {
		w, err := q.GetWorkload(ctx, tenant, id)
		if err != nil {
			return err
		}
		if w.PlacedClass == "" {
			if err := q.SetPlacement(ctx, id, class, uuid.Nil, ""); err != nil {
				return err
			}
			w.PlacedClass = class
		}
		for _, s := range states {
			if err := service.Transition(ctx, q, &w, s, "test", testutil.T0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// replicasNow is endpoint id's replicas, other than itself, by number, with their states.
func replicasNow(t *testing.T, svc *service.Service, p domain.Principal, id uuid.UUID) map[int]domain.Workload {
	t.Helper()
	list, err := svc.ListWorkloads(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]domain.Workload{}
	for _, w := range list {
		if w.ReplicaOf == id {
			out[w.Replica] = w
		}
	}
	return out
}

// An endpoint launched with replicas (ADR-0038): all of them fit the limits or none is made; each is
// a workload of its own, with its endpoint's name, waiting to be placed, and a timeline saying why.
func TestCreateWithReplicas(t *testing.T) {
	svc, _ := setup(t)
	ctx := context.Background()
	_, err := svc.CreateWorkload(ctx, testutil.Acme, replicated(3)) // acme's l40s quota is 2
	wantCode(t, err, domain.CodeQuotaExceeded)
	if list, _ := svc.ListWorkloads(ctx, testutil.Acme, false); len(list) != 0 {
		t.Fatalf("a launch over the limits left %d workloads", len(list))
	}
	for name, in := range map[string]service.CreateWorkloadInput{
		"nine replicas": replicated(9), "replicas of a notebook": func() service.CreateWorkloadInput {
			nb := notebook("nb", 1)
			nb.Replicas = 2
			return nb
		}(),
	} {
		if _, err := svc.CreateWorkload(ctx, testutil.Acme, in); code(err) != domain.CodeInvalid {
			t.Errorf("%s = %v; want invalid", name, err)
		}
	}
	e, err := svc.CreateWorkload(ctx, testutil.Acme, replicated(2))
	if err != nil || e.Replicas != 2 || e.Replica != 1 || e.IsReplica() {
		t.Fatalf("CreateWorkload = %+v, %v; want an endpoint of 2 replicas", e, err)
	}
	rs := replicasNow(t, svc, testutil.Acme, e.ID)
	two, ok := rs[2]
	if len(rs) != 1 || !ok || two.Name != e.Name || two.State != domain.StatePending || two.GPUClass != e.GPUClass ||
		two.Params[domain.ParamModelURI] != e.Params[domain.ParamModelURI] {
		t.Fatalf("replicas = %+v; want replica 2, a copy of its endpoint, waiting", rs)
	}
	if list, _ := svc.ListWorkloads(ctx, testutil.Acme, false); list[slices.IndexFunc(list, func(w domain.Workload) bool {
		return w.ID == e.ID
	})].Replicas != 2 {
		t.Error("the list doesn't count the endpoint's replicas")
	}
	evs, err := svc.WorkloadEvents(ctx, testutil.Acme, two.ID)
	if err != nil || len(evs) != 1 || !strings.Contains(evs[0].Reason, "replica 2") {
		t.Errorf("replica 2's timeline = %+v, %v; want why it exists", evs, err)
	}
	export, err := svc.ExportWorkload(ctx, testutil.Acme, e.ID)
	if err != nil || len(export.Replicas) != 1 || export.Replicas[0].ID != two.ID || export.Workload.Replicas != 2 {
		t.Errorf("export = %+v, %v; want its replicas listed", export.Replicas, err)
	}
	// Another team finds neither.
	for _, id := range []uuid.UUID{e.ID, two.ID} {
		_, err := svc.GetWorkload(ctx, testutil.Globex, id)
		wantCode(t, err, domain.CodeNotFound)
		_, err = svc.ScaleEndpoint(ctx, testutil.Globex, id, 1)
		wantCode(t, err, domain.CodeNotFound)
	}
}

// Replicas are stopped, started, and deleted with their endpoint, and refuse it on their own, naming
// their endpoint, so an endpoint can't be left half-stopped by mistake.
func TestReplicasFollowTheirEndpoint(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	e, err := svc.CreateWorkload(ctx, testutil.Acme, replicated(2))
	if err != nil {
		t.Fatal(err)
	}
	two := replicasNow(t, svc, testutil.Acme, e.ID)[2]
	for name, call := range map[string]func() error{
		"stop":   func() error { _, err := svc.StopWorkload(ctx, testutil.Acme, two.ID); return err },
		"start":  func() error { _, err := svc.StartWorkload(ctx, testutil.Acme, two.ID); return err },
		"delete": func() error { _, err := svc.DeleteWorkload(ctx, testutil.Acme, two.ID); return err },
		"scale":  func() error { _, err := svc.ScaleEndpoint(ctx, testutil.Acme, two.ID, 3); return err },
	} {
		if err := call(); code(err) != domain.CodeInvalid || !strings.Contains(err.Error(), e.ID.String()) {
			t.Errorf("%s on a replica = %v; want invalid, naming its endpoint", name, err)
		}
	}
	// Stop: those provisioning or running are stopped, and those still waiting, the endpoint's own
	// here, go straight to stopped, so none is placed later and serves a stopped endpoint.
	drive(t, st, e.TenantID, two.ID, "l40s-48gb", domain.StateProvisioning, domain.StateRunning)
	got, err := svc.StopWorkload(ctx, testutil.Acme, e.ID)
	if err != nil || got.State != domain.StateStopped {
		t.Fatalf("stopping an endpoint waiting to be placed, with a running replica = %s, %v; want it stopped", got.State, err)
	}
	if got := replicasNow(t, svc, testutil.Acme, e.ID)[2].State; got != domain.StateStopping {
		t.Errorf("replica 2 is %s; want stopping, with its endpoint", got)
	}
	_, err = svc.StopWorkload(ctx, testutil.Acme, e.ID)
	if code(err) != domain.CodeInvalidTransition || !strings.Contains(err.Error(), "replicas") {
		t.Errorf("stopping it again = %v; want invalid transition, about its replicas", err)
	}
	// Start: those stopped or failed, all of which must fit the limits again.
	drive(t, st, e.TenantID, two.ID, "", domain.StateFailed)
	nb, err := svc.CreateWorkload(ctx, testutil.Acme, notebook("nb", 1))
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.StartWorkload(ctx, testutil.Acme, e.ID)
	wantCode(t, err, domain.CodeQuotaExceeded) // two replicas, one GPU free
	if _, err := svc.DeleteWorkload(ctx, testutil.Acme, nb.ID); err != nil {
		t.Fatal(err)
	}
	got, err = svc.StartWorkload(ctx, testutil.Acme, e.ID)
	if err != nil || got.State != domain.StatePending || replicasNow(t, svc, testutil.Acme, e.ID)[2].State != domain.StatePending {
		t.Fatalf("start = %s, %v; want the endpoint and its replica waiting again", got.State, err)
	}
	// Delete: all of them.
	if _, err := svc.DeleteWorkload(ctx, testutil.Acme, e.ID); err != nil {
		t.Fatal(err)
	}
	if got := replicasNow(t, svc, testutil.Acme, e.ID)[2].State; got != domain.StateDeleting {
		t.Errorf("replica 2 is %s; want deleting, with its endpoint", got)
	}
}

// Endpoint keys are made for the endpoint, which opens all its replicas.
func TestReplicasHaveNoKeysOfTheirOwn(t *testing.T) {
	c := newClass(t)
	e, err := c.svc.CreateWorkload(c.ctx, c.s1, replicated(2))
	if err != nil {
		t.Fatal(err)
	}
	two := replicasNow(t, c.svc, c.s1, e.ID)[2]
	if _, err := c.svc.CreateEndpointKey(c.ctx, c.s1, two.ID, "app", 0, 0); code(err) != domain.CodeInvalid ||
		!strings.Contains(err.Error(), e.ID.String()) {
		t.Errorf("a key for a replica = %v; want invalid, naming its endpoint", err)
	}
	// Another member sees neither (ADR-0029).
	for _, id := range []uuid.UUID{e.ID, two.ID} {
		if _, err := c.svc.ScaleEndpoint(c.ctx, c.s2, id, 1); code(err) != domain.CodeNotFound {
			t.Errorf("another member scaling = %v; want not found", err)
		}
	}
}

// Scaling (ADR-0038): new replicas take the lowest free numbers and must fit the limits, and are added
// only while the endpoint waits or runs; removing takes those not running first, then those on a
// fallback, then the highest-numbered, never the endpoint.
func TestScaleEndpoint(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	in := replicated(1)
	in.Fallback = []string{"a100-80gb"}
	e, err := svc.CreateWorkload(ctx, testutil.Internal, in)
	if err != nil {
		t.Fatal(err)
	}
	for name, n := range map[string]int{"none": 0, "nine": 9} {
		if _, err := svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, n); code(err) != domain.CodeInvalid {
			t.Errorf("scaling to %s = %v; want invalid", name, err)
		}
	}
	nb, err := svc.CreateWorkload(ctx, testutil.Internal, notebook("nb", 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScaleEndpoint(ctx, testutil.Internal, nb.ID, 2); code(err) != domain.CodeInvalid {
		t.Errorf("scaling a notebook = %v; want invalid", err)
	}
	if _, err := svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, 5); code(err) != domain.CodeQuotaExceeded {
		t.Errorf("scaling past the quota (4 l40s, one held by the notebook) = %v; want quota exceeded", err)
	}
	got, err := svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, 3)
	if err != nil || got.Replicas != 3 {
		t.Fatalf("scale to 3 = %d, %v", got.Replicas, err)
	}
	rs := replicasNow(t, svc, testutil.Internal, e.ID)
	drive(t, st, e.TenantID, rs[2].ID, "a100-80gb", domain.StateProvisioning, domain.StateRunning) // on a fallback
	drive(t, st, e.TenantID, rs[3].ID, "l40s-48gb", domain.StateProvisioning, domain.StateRunning)
	if _, err := svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, 4); err != nil {
		t.Fatal(err)
	}
	// 4 is waiting, 2 runs on a fallback, 3 on the class asked for: 4 goes first, then 2.
	got, err = svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, 2)
	rs = replicasNow(t, svc, testutil.Internal, e.ID)
	if err != nil || got.Replicas != 2 || rs[3].State != domain.StateRunning || rs[2].State != domain.StateDeleting ||
		rs[4].State != domain.StateDeleting {
		t.Fatalf("scale to 2 = %d, %v; replicas %v; want 3 kept", got.Replicas, err, states(rs))
	}
	evs, _ := svc.WorkloadEvents(ctx, testutil.Internal, rs[4].ID)
	if last := evs[len(evs)-1]; !strings.Contains(last.Reason, "scaled the endpoint to 2") {
		t.Errorf("replica 4's last event = %q; want why it was removed", last.Reason)
	}
	// Numbers being deleted are still taken; the lowest free one is next.
	if _, err := svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, 3); err != nil {
		t.Fatal(err)
	}
	if rs = replicasNow(t, svc, testutil.Internal, e.ID); rs[5].State != domain.StatePending {
		t.Errorf("replicas %v; want 5 added while 2 and 4 are being deleted", states(rs))
	}
	if got, err := svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, 1); err != nil || got.Replicas != 1 || got.State != domain.StatePending {
		t.Errorf("scale to 1 = %+v, %v; want the endpoint alone, untouched", got, err)
	}
	// Not added to a stopped endpoint: it's started first.
	drive(t, st, e.TenantID, e.ID, "l40s-48gb", domain.StateProvisioning, domain.StateStopping, domain.StateStopped)
	if _, err := svc.ScaleEndpoint(ctx, testutil.Internal, e.ID, 2); code(err) != domain.CodeInvalidTransition {
		t.Errorf("adding to a stopped endpoint = %v; want invalid transition", err)
	}
}

func states(rs map[int]domain.Workload) map[int]domain.State {
	out := map[int]domain.State{}
	for n, r := range rs {
		out[n] = r.State
	}
	return out
}

// An endpoint's API opens while any of its replicas runs, even when its own doesn't; a replica's
// doesn't, since requests go to the endpoint.
func TestEndpointOpensWhileAReplicaRuns(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	e, err := svc.CreateWorkload(ctx, testutil.Acme, replicated(2))
	if err != nil {
		t.Fatal(err)
	}
	two := replicasNow(t, svc, testutil.Acme, e.ID)[2]
	if _, _, err := svc.OpenWorkload(ctx, testutil.Acme, e.ID); code(err) != domain.CodeConflict {
		t.Errorf("opening an endpoint with none running = %v; want conflict", err)
	}
	machine := uuid.New()
	err = st.InTx(ctx, func(q store.Queries) error {
		if err := q.CreateMachine(ctx, domain.Machine{ID: machine, TenantID: e.TenantID, Name: "m", Region: domain.RegionLocal,
			OS: "linux", Arch: "amd64", CPUs: 32, MemoryMiB: 65536, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}); err != nil {
			return err
		}
		return q.SetPlacement(ctx, two.ID, "l40s-48gb", machine, domain.DriverDocker)
	})
	if err != nil {
		t.Fatal(err)
	}
	drive(t, st, e.TenantID, two.ID, "", domain.StateProvisioning, domain.StateRunning)
	if _, _, err := svc.OpenWorkload(ctx, testutil.Acme, e.ID); err != nil {
		t.Errorf("opening an endpoint whose replica 2 runs = %v", err)
	}
	if _, _, err := svc.OpenWorkload(ctx, testutil.Acme, two.ID); code(err) != domain.CodeInvalid ||
		!strings.Contains(err.Error(), e.ID.String()) {
		t.Errorf("opening a replica = %v; want invalid, naming its endpoint", err)
	}
}
