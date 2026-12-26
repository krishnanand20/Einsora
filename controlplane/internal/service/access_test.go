package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// running stores a workload of acme's in the given state, as the controller would leave it: on a
// machine of acme's, or on none (Kubernetes).
func running(t *testing.T, st store.Store, kind domain.WorkloadKind, state domain.State, onMachine bool) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, testutil.Acme.TenantSlug)
		if err != nil {
			return err
		}
		var machine uuid.UUID
		if onMachine {
			machine = uuid.New()
			if err := q.CreateMachine(ctx, domain.Machine{ID: machine, TenantID: tn.ID, Name: "m-" + machine.String()[:8],
				Region: domain.RegionLocal, OS: "darwin", Arch: "arm64", CPUs: 8, MemoryMiB: 16384,
				Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}); err != nil {
				return err
			}
		}
		return q.CreateWorkload(ctx, domain.Workload{ID: id, TenantID: tn.ID, Name: "w", Kind: kind, State: state,
			ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1, CreatedBy: "t", MachineID: machine,
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Region: domain.RegionLocal})
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOpeningAWorkload(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	id := running(t, st, domain.KindNotebook, domain.StateRunning, true)

	open, err := svc.OpenWorkload(ctx, testutil.Acme, id)
	ticket := open.Ticket
	if err != nil || open.Kind != domain.KindNotebook || !strings.HasPrefix(ticket, "tat_") || !open.Expires.Equal(testutil.T0.Add(service.AccessTicketTTL)) {
		t.Fatalf("OpenWorkload = %+v, %v", open, err)
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		got, err := q.UseAccessTicket(ctx, credential.HashToken(ticket), testutil.T0)
		if err != nil || got.WorkloadID != id || got.Subject != testutil.Acme.Actor() {
			t.Errorf("the stored ticket = %+v, %v", got, err)
		}
		if _, err := q.UseAccessTicket(ctx, credential.HashToken(ticket), testutil.T0); !domain.IsNotFound(err) {
			t.Errorf("a ticket used twice: %v; want not found", err)
		}
		evs, _ := q.Events(ctx, id)
		if len(evs) != 1 || evs[0].From != evs[0].To || evs[0].Reason != "opening in the browser requested by "+testutil.Acme.Actor() {
			t.Errorf("timeline = %+v; want a note saying who opened it", evs)
		}
		return nil
	})

	// Another tenant can't, and can't tell it exists.
	_, err = svc.OpenWorkload(ctx, testutil.Globex, id)
	wantCode(t, err, domain.CodeNotFound)
	_, err = svc.OpenWorkload(ctx, testutil.Acme, uuid.New())
	wantCode(t, err, domain.CodeNotFound)
}

func TestOnlyRunningWorkloadsOnAMachineOpen(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	tests := []struct {
		name      string
		kind      domain.WorkloadKind
		state     domain.State
		onMachine bool
		want      domain.Code
	}{
		{"a notebook still starting", domain.KindNotebook, domain.StateProvisioning, true, domain.CodeConflict},
		{"a stopped notebook", domain.KindNotebook, domain.StateStopped, true, domain.CodeConflict},
		{"an endpoint still starting", domain.KindEndpoint, domain.StateProvisioning, true, domain.CodeConflict},
		{"a notebook on Kubernetes", domain.KindNotebook, domain.StateRunning, false, domain.CodeInvalid},
		{"a VM still starting", domain.KindVM, domain.StateProvisioning, true, domain.CodeConflict},
		{"a stopped VM", domain.KindVM, domain.StateStopped, true, domain.CodeConflict},
		{"a VM on Kubernetes", domain.KindVM, domain.StateRunning, false, domain.CodeInvalid},
	}
	for _, tt := range tests {
		id := running(t, st, tt.kind, tt.state, tt.onMachine)
		if _, err := svc.OpenWorkload(ctx, testutil.Acme, id); !hasCode(err, tt.want) {
			t.Errorf("%s: %v; want %s", tt.name, err, tt.want)
		}
	}
}

// A running VM's ticket is for one SSH connection (ADR-0046), and its timeline says who asked. Its
// team's admins get one, as its creator does; another member and another tenant get a 404.
func TestSSHTickets(t *testing.T) {
	svc, st := setup(t)
	ctx := context.Background()
	id := running(t, st, domain.KindVM, domain.StateRunning, true)
	open, err := svc.OpenWorkload(ctx, testutil.Acme, id)
	if err != nil || open.Kind != domain.KindVM || !strings.HasPrefix(open.Ticket, "tat_") || !open.Expires.Equal(testutil.T0.Add(service.AccessTicketTTL)) {
		t.Fatalf("OpenWorkload = %+v, %v; want a ticket for a minute", open, err)
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		got, err := q.UseAccessTicket(ctx, credential.HashToken(open.Ticket), testutil.T0)
		if err != nil || got.WorkloadID != id || got.Subject != testutil.Acme.Actor() {
			t.Errorf("the stored ticket = %+v, %v", got, err)
		}
		evs, _ := q.Events(ctx, id)
		if len(evs) != 1 || evs[0].From != evs[0].To || evs[0].Reason != "an SSH connection requested by "+testutil.Acme.Actor() {
			t.Errorf("timeline = %+v; want a note saying who asked", evs)
		}
		return nil
	})
	member := testutil.Acme
	member.UserID, member.Role = uuid.New(), domain.RoleMember
	for who, p := range map[string]domain.Principal{"a member who didn't launch it": member, "another tenant": testutil.Globex} {
		if open, err := svc.OpenWorkload(ctx, p, id); !hasCode(err, domain.CodeNotFound) || open.Ticket != "" {
			t.Errorf("%s: %+v, %v; want not found", who, open, err)
		}
	}
}

func TestEndpointAccessDoesNotIssueABrowserTicket(t *testing.T) {
	svc, st := setup(t)
	id := running(t, st, domain.KindEndpoint, domain.StateRunning, true)
	open, err := svc.OpenWorkload(context.Background(), testutil.Acme, id)
	if err != nil || open != (service.Opening{Kind: domain.KindEndpoint}) {
		t.Fatalf("endpoint access = %+v, %v; want no ticket or expiry", open, err)
	}
	_, err = svc.OpenWorkload(context.Background(), testutil.Globex, id)
	wantCode(t, err, domain.CodeNotFound)
}

// Expired tickets are cleared as new ones are made, so the table doesn't grow.
func TestExpiredTicketsAreCleared(t *testing.T) {
	st := testutil.SeededStore(t)
	clock := testutil.NewClock(testutil.T0)
	svc := service.New(st, testutil.Catalog(t), clock.Now)
	ctx := context.Background()
	id := running(t, st, domain.KindNotebook, domain.StateRunning, true)
	old, err := svc.OpenWorkload(ctx, testutil.Acme, id)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(service.AccessTicketTTL + time.Second)
	if _, err := svc.OpenWorkload(ctx, testutil.Acme, id); err != nil {
		t.Fatal(err)
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		if _, err := q.UseAccessTicket(ctx, credential.HashToken(old.Ticket), testutil.T0); !domain.IsNotFound(err) {
			t.Errorf("an expired ticket is still there: %v", err)
		}
		return nil
	})
}

func hasCode(err error, want domain.Code) bool {
	got, ok := domain.CodeOf(err)
	return ok && got == want
}
