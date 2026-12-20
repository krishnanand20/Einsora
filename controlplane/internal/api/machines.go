package api

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// machineView is one of the caller's own machines (ADR-0013): its name is the label its agent
// registered, shown only to its owner. It never carries addresses, paths, or another tenant's work.
type machineView struct {
	ID           uuid.UUID           `json:"id"`
	Name         string              `json:"name"`
	Region       domain.Region       `json:"region"`
	OS           string              `json:"os"`
	Arch         string              `json:"arch"`
	CPUs         int                 `json:"cpus"`
	MemoryMiB    int64               `json:"memory_mib"`
	Accelerators []acceleratorView   `json:"accelerators"`
	Sharing      domain.SharingLevel `json:"sharing"`
	// Status is online or offline, from when its agent was last seen (seen within the last
	// domain.MachineSeenWithin); last_seen_at is absent until it's been seen at all.
	Status           string                  `json:"status"`
	LastSeenAt       *time.Time              `json:"last_seen_at,omitempty"`
	Workloads        int                     `json:"workloads"` // your workloads holding it now: provisioning, running, stopping, or being deleted
	CreatedAt        time.Time               `json:"created_at"`
	AgentCertificate *machineCertificateView `json:"agent_certificate,omitempty"`
}

// acceleratorView is a machine's GPUs of one model, as its agent reported them, and the class they
// run as here (ADR-0044), absent when none the team may launch takes them.
type acceleratorView struct {
	domain.Accelerator
	GPUClass string `json:"gpu_class,omitempty"`
}

type machineCertificateView struct {
	Status    string     `json:"status"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

func toMachineView(m service.MachineInfo) machineView {
	v := machineView{
		ID: m.ID, Name: m.Name, Region: m.Region, OS: m.OS, Arch: m.Arch, CPUs: m.CPUs, MemoryMiB: m.MemoryMiB,
		Accelerators: make([]acceleratorView, len(m.Accelerators)), Sharing: m.Sharing, Status: "offline", Workloads: m.Workloads, CreatedAt: m.CreatedAt,
	}
	for i, a := range m.Accelerators {
		v.Accelerators[i] = acceleratorView{Accelerator: a}
		if i < len(m.GPUClasses) {
			v.Accelerators[i].GPUClass = m.GPUClasses[i]
		}
	}
	if m.Online {
		v.Status = "online"
	}
	if !m.LastSeenAt.IsZero() {
		seen := m.LastSeenAt
		v.LastSeenAt = &seen
	}
	if c := m.AgentCertificate; c != nil {
		v.AgentCertificate = &machineCertificateView{Status: c.Status, ExpiresAt: c.ExpiresAt}
		if !c.RevokedAt.IsZero() {
			v.AgentCertificate.RevokedAt = &c.RevokedAt
		}
	}
	return v
}

func (s *Server) listMachines(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	machines, err := s.svc.ListMachines(r.Context(), p)
	if err != nil {
		return err
	}
	out := listView[machineView]{Items: make([]machineView, 0, len(machines))}
	for _, m := range machines {
		out.Items = append(out.Items, toMachineView(m))
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) getMachine(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "machine")
	if err != nil {
		return err
	}
	m, err := s.svc.GetMachine(r.Context(), p, id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toMachineView(m))
	return nil
}
