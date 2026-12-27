package vmguest

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Validate checks that w describes a VM a driver can make: on CPUs only, so far, with every number in
// range and an SSH key, without which nobody could log in. The control plane checked all of it; a bug
// there must not reach what runs the VM.
func Validate(w protocol.Desired) error {
	switch {
	case w.ID == uuid.Nil || w.Attempt < 1:
		return fmt.Errorf("a VM needs an ID and an attempt")
	case w.Kind != domain.KindVM:
		return fmt.Errorf("this driver runs VMs, not %ss", w.Kind)
	case w.Accelerator != domain.AcceleratorCPU || w.Devices != 0:
		return fmt.Errorf("this driver's VMs get no GPUs yet")
	case w.VCPUs < 1 || w.VCPUs > 1024:
		return fmt.Errorf("a VM needs between 1 and 1024 vCPUs, got %d", w.VCPUs)
	case w.MemoryMiB < 512 || w.MemoryMiB > 64<<20:
		return fmt.Errorf("a VM needs between 512 MiB and 64 TiB of memory, got %d MiB", w.MemoryMiB)
	case w.DiskGiB < 4 || w.DiskGiB > 64<<10:
		return fmt.Errorf("a VM needs a disk of 4 GiB to 64 TiB, got %d GiB", w.DiskGiB)
	case w.SSHPublicKey == "" || len(w.SSHPublicKey) > 4096 || strings.IndexFunc(w.SSHPublicKey, unicode.IsControl) >= 0:
		return fmt.Errorf("a VM needs one SSH public key")
	}
	return nil
}

// HasVMs reports whether a driver with this state directory has any workloads.
func HasVMs(root string) bool {
	entries, err := os.ReadDir(filepath.Join(root, "workloads"))
	return err == nil && slices.ContainsFunc(entries, func(e os.DirEntry) bool { return uuid.Validate(e.Name()) == nil })
}
