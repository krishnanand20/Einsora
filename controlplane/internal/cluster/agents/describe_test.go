package agents

import (
	"slices"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func TestDescribeDockerUsesContainerImageAndExactPlacedModels(t *testing.T) {
	h := &Hub{catalog: testutil.Catalog(t)}
	w := domain.Workload{ImageID: "openai-endpoint", GPUClass: "apple-silicon-32gb", PlacedClass: "l40s-48gb", GPUCount: 1, Driver: domain.DriverDocker}
	var d protocol.Desired
	if err := h.describe(&d, w, domain.Machine{}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(d.Runtime.Ref, "vllm/vllm-openai:v0.11.0@sha256:") || d.Runtime.Server != "vllm" || d.Runtime.ModelFormat != "safetensors" || d.Accelerator != domain.AcceleratorNVIDIA || !slices.Contains(d.DeviceModels, "NVIDIA L40S") {
		t.Fatalf("incorrect Docker desired runtime: %+v", d)
	}
	w.Driver = domain.DriverSim
	if err := h.describe(&d, w, domain.Machine{}); err != nil {
		t.Fatal(err)
	}
	if d.Runtime.Ref != "einsora-vllm" {
		t.Fatal("Docker image replaced the Kubernetes runtime identifier")
	}
}

func TestDescribeAnyModelClassNamesTheMachinesCards(t *testing.T) {
	h := &Hub{catalog: testutil.Catalog(t)}
	m := domain.Machine{Region: domain.RegionLocal, Accelerators: []domain.Accelerator{
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3060", Count: 1, MemoryMiB: 12288},
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3090", Count: 1, MemoryMiB: 24576},
	}}
	w := domain.Workload{ImageID: "pytorch-notebook", PlacedClass: "nvidia-12gb", GPUCount: 1, Driver: domain.DriverDocker}
	var d protocol.Desired
	if err := h.describe(&d, w, m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.DeviceModels, []string{"NVIDIA GeForce RTX 3060"}) || d.Devices != 1 || d.Accelerator != domain.AcceleratorNVIDIA {
		t.Fatalf("a class by memory must name only this machine's cards in it: %+v", d)
	}
	d = protocol.Desired{}
	if err := h.describe(&d, w, domain.Machine{Region: domain.RegionLocal}); err != nil {
		t.Fatal(err)
	}
	if len(d.DeviceModels) != 0 {
		t.Fatalf("a machine without such a card must name none, so the agent refuses: %+v", d.DeviceModels)
	}
}

func TestDescribeCPURuntimeForNativeAndDocker(t *testing.T) {
	h := &Hub{catalog: testutil.Catalog(t)}
	for driver, ref := range map[string]string{domain.DriverMacOSNative: "jupyterlab-pytorch-mps", domain.DriverDocker: "ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0"} {
		w := domain.Workload{ImageID: "pytorch-notebook", PlacedClass: "cpu-2c-8g", GPUCount: 1, Driver: driver}
		var d protocol.Desired
		if err := h.describe(&d, w, domain.Machine{}); err != nil {
			t.Fatal(err)
		}
		if d.Runtime.Ref != ref || d.Devices != 0 || d.Accelerator != domain.AcceleratorCPU || d.VCPUs != 2 || d.MemoryMiB != 8*1024 {
			t.Fatalf("incorrect CPU desired state: %+v", d)
		}
	}
}
