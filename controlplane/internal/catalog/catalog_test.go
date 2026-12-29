package catalog_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/inventory"
	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// The real catalog: the image decides the model format (ADR-0013, ADR-0022). Safetensors models
// are served by vLLM on NVIDIA and MLX on Apple Silicon; GGUF models by llama.cpp on Apple Silicon,
// NVIDIA, and CPU. Nothing serves endpoints on AMD yet.
func TestEndpointRuntimePerAccelerator(t *testing.T) {
	cat := testutil.Catalog(t)
	for _, tt := range []struct {
		image  string
		format string
		want   map[domain.AcceleratorKind]string
	}{
		{"openai-endpoint", "safetensors", map[domain.AcceleratorKind]string{
			domain.AcceleratorNVIDIA: "vllm", domain.AcceleratorApple: "mlx", domain.AcceleratorCPU: "", domain.AcceleratorAMD: "",
		}},
		{"gguf-endpoint", "gguf", map[domain.AcceleratorKind]string{
			domain.AcceleratorNVIDIA: "llama.cpp", domain.AcceleratorApple: "llama.cpp", domain.AcceleratorCPU: "llama.cpp", domain.AcceleratorAMD: "",
		}},
	} {
		img, ok := cat.Image(tt.image)
		if !ok {
			t.Fatalf("%s missing from the catalog", tt.image)
		}
		for accel, want := range tt.want {
			r, ok := img.RuntimeFor(accel)
			if ok != (want != "") || ok && (r.Server != want || r.ModelFormat != tt.format) {
				t.Errorf("%s on %s: runtime = %+v, %v; want %q", tt.image, accel, r, ok, want)
			}
		}
	}
	if cat.DefaultRegion() != domain.RegionLocal {
		t.Errorf("default region = %q, want local", cat.DefaultRegion())
	}
}

func TestValidate(t *testing.T) {
	valid := func() catalog.Catalog {
		return catalog.Catalog{
			Regions: []catalog.Region{{ID: "local"}, {ID: "eu-fra-1"}},
			GPUClasses: []catalog.GPUClass{
				{ID: "l40s", Accelerator: domain.AcceleratorNVIDIA, VRAMGB: 48, ContainerResource: "nvidia.com/gpu", VCPUsPerGPU: 8, MemoryGiBPerGPU: 64, Regions: []domain.Region{"eu-fra-1"}},
				{ID: "mac", Accelerator: domain.AcceleratorApple, VRAMGB: 32, VCPUsPerGPU: 8, MemoryGiBPerGPU: 32},
				{ID: "cpu", Accelerator: domain.AcceleratorCPU, VCPUsPerGPU: 4, MemoryGiBPerGPU: 16},
			},
			Images: []catalog.Image{{ID: "ep", Kind: domain.KindEndpoint, Runtimes: []catalog.Runtime{
				{Accelerators: []domain.AcceleratorKind{domain.AcceleratorNVIDIA}, Server: "vllm", ModelFormat: "safetensors", Ref: "einsora-vllm"},
			}}},
		}
	}
	c := valid()
	if err := c.Validate(); err != nil {
		t.Fatalf("valid catalog: %v", err)
	}
	tests := map[string]struct {
		mutate func(*catalog.Catalog)
		want   string
	}{
		"no regions":              {func(c *catalog.Catalog) { c.Regions = nil }, "at least one"},
		"bad region id":           {func(c *catalog.Catalog) { c.Regions[1].ID = "EU Frankfurt" }, "invalid or duplicate"},
		"class in unknown region": {func(c *catalog.Catalog) { c.GPUClasses[0].Regions = []domain.Region{"us-east-1"} }, "isn't in the catalog"},
		"no accelerator":          {func(c *catalog.Catalog) { c.GPUClasses[0].Accelerator = "" }, "accelerator must be"},
		"nvidia without resource": {func(c *catalog.Catalog) { c.GPUClasses[0].ContainerResource = "" }, "container_resource is required"},
		"apple on kubernetes":     {func(c *catalog.Catalog) { c.GPUClasses[1].ContainerResource = "nvidia.com/gpu" }, "only on node agents"},
		"gpu without memory":      {func(c *catalog.Catalog) { c.GPUClasses[1].VRAMGB = 0 }, "vram_gb must be positive"},
		"image without runtimes":  {func(c *catalog.Catalog) { c.Images[0].Runtimes = nil }, "at least one runtime"},
		"endpoint without server": {func(c *catalog.Catalog) { c.Images[0].Runtimes[0].Server = "" }, "name their model server"},
		"unknown accelerator":     {func(c *catalog.Catalog) { c.Images[0].Runtimes[0].Accelerators = []domain.AcceleratorKind{"tpu"} }, "unknown accelerator"},
		"endpoint without format": {func(c *catalog.Catalog) { c.Images[0].Runtimes[0].ModelFormat = "" }, "model_format must be"},
		"any model on apple":      {func(c *catalog.Catalog) { c.GPUClasses[1].AnyModel = true }, "any_model is for NVIDIA and AMD"},
		"any model and models": {func(c *catalog.Catalog) {
			c.GPUClasses[0].AnyModel, c.GPUClasses[0].Models = true, []string{"NVIDIA L40S"}
		}, "any model or lists its models"},
		"an ssh user for a notebook": {func(c *catalog.Catalog) {
			c.Images[0].Kind, c.Images[0].SSHUser = domain.KindNotebook, "ubuntu"
		}, "ssh_user is a VM image's"},
		"an ssh user that's an option": {func(c *catalog.Catalog) {
			c.Images[0].Kind, c.Images[0].SSHUser = domain.KindVM, "-oProxyCommand=evil"
		}, "ssh_user is a VM image's"},
		"any model on kubernetes": {func(c *catalog.Catalog) { c.GPUClasses[0].AnyModel = true }, "only on node agents"},
		"two classes by memory of one size": {func(c *catalog.Catalog) {
			c.GPUClasses = append(c.GPUClasses,
				catalog.GPUClass{ID: "nvidia-12gb", Accelerator: domain.AcceleratorNVIDIA, AnyModel: true, VRAMGB: 12, VCPUsPerGPU: 4, MemoryGiBPerGPU: 8},
				catalog.GPUClass{ID: "geforce-12gb", Accelerator: domain.AcceleratorNVIDIA, AnyModel: true, VRAMGB: 12, VCPUsPerGPU: 4, MemoryGiBPerGPU: 8})
		}, "already takes nvidia devices of 12 GB"},
	}
	for name, tt := range tests {
		c := valid()
		tt.mutate(&c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want mention of %q", name, err, tt.want)
		}
	}
	// A class by memory runs only on agents, so it needs no Kubernetes resource (ADR-0044).
	c = valid()
	c.GPUClasses = append(c.GPUClasses, catalog.GPUClass{ID: "nvidia-12gb", Accelerator: domain.AcceleratorNVIDIA, AnyModel: true, VRAMGB: 12, VCPUsPerGPU: 4, MemoryGiBPerGPU: 8})
	if err := c.Validate(); err != nil {
		t.Errorf("a class by memory: %v", err)
	}
}

// repoFile finds path relative to the repository root, above the test's working directory.
func repoFile(t *testing.T, path string) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, path)); err == nil {
			return filepath.Join(dir, path)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("%s not found above the working directory", path)
		}
		dir = parent
	}
}

// The Datacenter catalog offers only what its Kubernetes backend can run, and lists every
// environment's region, so no workload is created somewhere no controller serves.
func TestDatacenterCatalog(t *testing.T) {
	cat, err := catalog.Load(repoFile(t, "deploy/catalog.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range cat.GPUClasses {
		if g.ContainerResource == "" {
			t.Errorf("class %s has no Kubernetes resource, so the Datacenter can't run it", g.ID)
		}
	}
	// Nor an endpoint whose model format Kubernetes doesn't serve, such as GGUF (ADR-0022): it would
	// be accepted, then fail at admission.
	for _, img := range cat.Images {
		for _, r := range img.Runtimes {
			for _, a := range r.Accelerators {
				if _, ok := img.LaunchRuntime(a, ""); !ok {
					t.Errorf("image %s on %s has no runtime Kubernetes serves", img.ID, a)
				}
			}
		}
	}
	envs, err := filepath.Glob(filepath.Join(filepath.Dir(repoFile(t, "deploy/catalog.yaml")), "environments", "*.yaml"))
	if err != nil || len(envs) == 0 {
		t.Fatalf("environment files: %v, %v", envs, err)
	}
	for _, env := range envs {
		raw, err := os.ReadFile(env) //nolint:gosec // a path the test globbed from the repository
		if err != nil {
			t.Fatal(err)
		}
		var values struct {
			Region domain.Region `json:"region"`
		}
		if err := yaml.Unmarshal(raw, &values); err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if _, ok := cat.Region(values.Region); !ok {
			t.Errorf("%s: region %q isn't in deploy/catalog.yaml", filepath.Base(env), values.Region)
		}
	}
}

// The launch rules (rule 4, rule 6, ADR-0009), against the real catalog.
func TestCheckLaunch(t *testing.T) {
	cat := testutil.Catalog(t)
	class := func(id string) catalog.GPUClass {
		g, ok := cat.GPUClass(id)
		if !ok {
			t.Fatalf("class %s missing", id)
		}
		return g
	}
	image := func(id string) catalog.Image {
		img, ok := cat.Image(id)
		if !ok {
			t.Fatalf("image %s missing", id)
		}
		return img
	}
	macVM := catalog.Image{ID: "macos", Kind: domain.KindVM, Runtimes: []catalog.Runtime{
		{Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple}, Ref: "macos-15"},
	}}
	tests := []struct {
		name   string
		tier   domain.IsolationTier
		class  catalog.GPUClass
		image  catalog.Image
		region domain.Region
		want   string // "" = allowed
		server string
	}{
		{"owner's notebook on a Mac", domain.TierTrusted, class("apple-silicon-32gb"), image("pytorch-notebook"), "local", "", ""},
		{"owner's endpoint on a Mac uses MLX", domain.TierTrusted, class("apple-silicon-32gb"), image("openai-endpoint"), "local", "", "mlx"},
		{"invited user's notebook on a Mac", domain.TierUntrusted, func() catalog.GPUClass {
			g := class("apple-silicon-32gb")
			g.InternalOnly = false // even if an operator offers Apple classes to everyone
			return g
		}(), image("pytorch-notebook"), "local", "only the machine's owner", ""},
		{"invited user's endpoint on a Mac", domain.TierUntrusted, func() catalog.GPUClass {
			g := class("apple-silicon-32gb")
			g.InternalOnly = false
			return g
		}(), image("openai-endpoint"), "local", "only the machine's owner", ""},
		{"invited user's macOS VM", domain.TierUntrusted, func() catalog.GPUClass {
			g := class("apple-silicon-32gb")
			g.InternalOnly = false
			return g
		}(), macVM, "local", "", ""},
		{"hidden class", domain.TierUntrusted, class("apple-silicon-32gb"), image("openai-endpoint"), "local", "isn't available", ""},
		{"safetensors endpoint on CPU", domain.TierTrusted, class("cpu-4c-16g"), image("openai-endpoint"), "local", "can't run on gpu_class", ""},
		{"GGUF endpoint on CPU uses llama.cpp", domain.TierUntrusted, class("cpu-4c-16g"), image("gguf-endpoint"), "local", "", "llama.cpp"},
		{"owner's GGUF endpoint on a Mac uses llama.cpp", domain.TierTrusted, class("apple-silicon-32gb"), image("gguf-endpoint"), "local", "", "llama.cpp"},
		{"invited user's GGUF endpoint on a Mac", domain.TierUntrusted, func() catalog.GPUClass {
			g := class("apple-silicon-32gb")
			g.InternalOnly = false
			return g
		}(), image("gguf-endpoint"), "local", "only the machine's owner", ""},
		{"NVIDIA endpoint uses vLLM", domain.TierUntrusted, class("l40s-48gb"), image("openai-endpoint"), "local", "", "vllm"},
		{"invited user's CPU VM", domain.TierUntrusted, class("cpu-2c-4g"), image("ubuntu-24.04"), "local", "", ""},
		{"CPU VM image on a GPU", domain.TierTrusted, class("l40s-48gb"), image("ubuntu-24.04"), "local", "can't run on gpu_class", ""},
		{"GPU VM image on CPUs", domain.TierTrusted, class("cpu-2c-4g"), image("ubuntu-24.04-cuda"), "local", "can't run on gpu_class", ""},
		{"VM on a GPU class node agents can't pass through yet", domain.TierTrusted, class("nvidia-24gb"), image("ubuntu-24.04-cuda"), "local", "cannot be attached to VMs", ""},
		{"unknown region", domain.TierTrusted, func() catalog.GPUClass {
			g := class("l40s-48gb")
			g.Regions = []domain.Region{"local"}
			return g
		}(), image("openai-endpoint"), "eu-fra-1", "isn't offered in region", ""},
	}
	for _, tt := range tests {
		runtime, err := catalog.CheckLaunch(tt.tier, tt.class, tt.image, tt.image.Kind, tt.region)
		switch {
		case tt.want == "" && err != nil:
			t.Errorf("%s: %v", tt.name, err)
		case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		case runtime.Server != tt.server:
			t.Errorf("%s: server = %q, want %q", tt.name, runtime.Server, tt.server)
		}
	}
}

// The workload's own kind is what's checked: an image whose kind changed in the catalog can't turn
// an untrusted notebook on a Mac into an allowed "VM".
func TestCheckLaunchUsesTheWorkloadsKind(t *testing.T) {
	g, _ := testutil.Catalog(t).GPUClass("apple-silicon-32gb")
	g.InternalOnly = false
	nowAVM := catalog.Image{ID: "pytorch-notebook", Kind: domain.KindVM, Runtimes: []catalog.Runtime{
		{Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple}, Ref: "x"},
	}}
	if _, err := catalog.CheckLaunch(domain.TierUntrusted, g, nowAVM, domain.KindNotebook, "local"); err == nil ||
		!strings.Contains(err.Error(), "no longer a notebook image") {
		t.Fatalf("err = %v", err)
	}
}

// Agents' devices match classes: NVIDIA by model name, or else by the largest tier its memory
// reaches, within 7% (ADR-0044); a Mac by the largest tier its unified memory holds. Nothing matches
// below the smallest tier, an accelerator with no classes, or a region the class isn't in.
func TestDevicesOn(t *testing.T) {
	c := testutil.Catalog(t)
	gib := func(n int64) int64 { return n * 1024 }
	for name, tt := range map[string]struct {
		accelerators []domain.Accelerator
		want         map[string]int
	}{
		"two L40S": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA L40S", Count: 2, MemoryMiB: 46068}},
			map[string]int{"l40s-48gb": 2}},
		"model names ignore case": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "nvidia geforce rtx 4090", Count: 1}},
			map[string]int{"rtx4090-24gb": 1}},
		"an unlisted card that reports no memory": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA T4", Count: 1}},
			map[string]int{}},
		"a T4 is the 16 GB tier": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "Tesla T4", Count: 1, MemoryMiB: 15360}},
			map[string]int{"nvidia-16gb": 1}},
		"an 8 GB card reporting a little less": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3070", Count: 1, MemoryMiB: 8188}},
			map[string]int{"nvidia-8gb": 1}},
		"a 10 GB card is the 8 GB tier": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3080", Count: 2, MemoryMiB: 10240}},
			map[string]int{"nvidia-8gb": 2}},
		"an A100 not listed by name goes by memory": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA A100-SXM4-80GB", Count: 1, MemoryMiB: 81920}},
			map[string]int{"nvidia-80gb": 1}},
		"a 2 GB card has no tier": {[]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce GT 1030", Count: 1, MemoryMiB: 2048}},
			map[string]int{}},
		"AMD has no classes yet": {[]domain.Accelerator{{Kind: domain.AcceleratorAMD, Model: "AMD Radeon RX 7900 XTX", Count: 1, MemoryMiB: 24560}},
			map[string]int{}},
		"a listed card and an unlisted one": {[]domain.Accelerator{
			{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 4090", Count: 1, MemoryMiB: 24564},
			{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3060", Count: 1, MemoryMiB: 12288},
		}, map[string]int{"rtx4090-24gb": 1, "nvidia-12gb": 1}},
		"a 36 GB Mac is the 32 GB tier": {[]domain.Accelerator{{Kind: domain.AcceleratorApple, Model: "Apple M3 Pro", Count: 1, MemoryMiB: gib(36)}},
			map[string]int{"apple-silicon-32gb": 1}},
		"a 16 GB Mac": {[]domain.Accelerator{{Kind: domain.AcceleratorApple, Model: "Apple M2", Count: 1, MemoryMiB: gib(16)}},
			map[string]int{"apple-silicon-16gb": 1}},
		"an 8 GB Mac": {[]domain.Accelerator{{Kind: domain.AcceleratorApple, Model: "Apple M1", Count: 1, MemoryMiB: gib(8)}},
			map[string]int{"apple-silicon-8gb": 1}},
	} {
		if got := c.DevicesOn(tt.accelerators, "local"); !maps.Equal(got, tt.want) {
			t.Errorf("%s: DevicesOn = %v, want %v", name, got, tt.want)
		}
	}
	limited := *c
	limited.GPUClasses = slices.Clone(c.GPUClasses)
	for i := range limited.GPUClasses {
		limited.GPUClasses[i].Regions = []domain.Region{"eu-fra-1"}
	}
	if got := limited.DevicesOn([]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA L40S", Count: 1}}, "local"); len(got) != 0 {
		t.Errorf("in a region without the class: %v", got)
	}
	if got := limited.DevicesOn([]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3060", Count: 1, MemoryMiB: 12288}}, "local"); len(got) != 0 {
		t.Errorf("in a region without any class by memory: %v", got)
	}
	// A model's class elsewhere doesn't stop the card here: it goes by memory.
	elsewhere := *c
	elsewhere.GPUClasses = slices.Clone(c.GPUClasses)
	for i, g := range elsewhere.GPUClasses {
		if g.ID == "l40s-48gb" {
			elsewhere.GPUClasses[i].Regions = []domain.Region{"eu-fra-1"}
		}
	}
	if got := elsewhere.DevicesOn([]domain.Accelerator{{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA L40S", Count: 1, MemoryMiB: 46068}}, "local"); !maps.Equal(got, map[string]int{"nvidia-48gb": 1}) {
		t.Errorf("an L40S where its class isn't offered: %v", got)
	}
}

// Every GPU class an agent can offer fits what an agent offers of a typical machine with that GPU
// (ADR-0044), or a GPU it detects would never run anything. Linux reports about 4% less memory than
// is installed; a Mac reports all of it.
func TestClassesFitTheMachinesThatHaveThem(t *testing.T) {
	c := testutil.Catalog(t)
	typical := map[string]struct {
		installedGB, cpus int
		linux             bool
	}{
		"nvidia-4gb": {8, 4, true}, "nvidia-6gb": {16, 8, true}, "nvidia-8gb": {16, 8, true},
		"nvidia-12gb": {16, 8, true}, "nvidia-16gb": {16, 8, true}, "nvidia-24gb": {32, 12, true},
		"nvidia-32gb": {32, 16, true}, "nvidia-48gb": {64, 16, true}, "nvidia-80gb": {128, 32, true},
		"nvidia-96gb": {128, 24, true}, "rtx4090-24gb": {32, 16, true}, "l40s-48gb": {64, 16, true},
		"a100-80gb": {128, 32, true}, "apple-silicon-8gb": {8, 8, false}, "apple-silicon-16gb": {16, 8, false},
		"apple-silicon-32gb": {32, 8, false}, "apple-silicon-64gb": {64, 10, false}, "apple-silicon-128gb": {128, 16, false},
		"cpu-2c-4g": {8, 4, true}, "cpu-2c-8g": {16, 4, true}, "cpu-4c-16g": {32, 8, true}, "cpu-16c-64g": {128, 24, true},
	}
	for _, g := range c.GPUClasses {
		m, ok := typical[g.ID]
		if !ok {
			t.Errorf("class %s: say what machine it must fit", g.ID)
			continue
		}
		mem := int64(m.installedGB) * 1024
		if m.linux {
			mem = mem * 96 / 100
		}
		cpus, usable := inventory.Usable(m.cpus, mem)
		if g.VCPUsPerGPU > cpus || int64(g.MemoryGiBPerGPU)*1024 > usable {
			t.Errorf("class %s asks for %d vCPUs and %d GiB, but a %d GB machine with %d CPUs offers %d and %d MiB",
				g.ID, g.VCPUsPerGPU, g.MemoryGiBPerGPU, m.installedGB, m.cpus, cpus, usable)
		}
	}
}

// An agent is told which of its GPUs a class by memory may use: the models in that class, once each.
func TestModelsFor(t *testing.T) {
	c := testutil.Catalog(t)
	machine := []domain.Accelerator{
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3060", Count: 1, MemoryMiB: 12288},
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3060", Count: 1, MemoryMiB: 12288},
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA RTX A2000 12GB", Count: 1, MemoryMiB: 12282},
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3090", Count: 1, MemoryMiB: 24576},
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 4090", Count: 1, MemoryMiB: 24564},
	}
	for class, want := range map[string][]string{
		"nvidia-12gb":  {"NVIDIA GeForce RTX 3060", "NVIDIA RTX A2000 12GB"},
		"nvidia-24gb":  {"NVIDIA GeForce RTX 3090"},
		"rtx4090-24gb": {"NVIDIA GeForce RTX 4090"},
		"nvidia-8gb":   nil,
	} {
		if got := c.ModelsFor(class, machine, "local"); !slices.Equal(got, want) {
			t.Errorf("%s: ModelsFor = %v, want %v", class, got, want)
		}
	}
}

func TestModelsBelongToOneClass(t *testing.T) {
	c := testutil.Catalog(t)
	dup := *c
	dup.GPUClasses = slices.Clone(c.GPUClasses)
	for i, g := range dup.GPUClasses {
		if g.ID == "a100-80gb" {
			dup.GPUClasses[i].Models = []string{"nvidia l40s"}
		}
	}
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "already class") {
		t.Errorf("a model in two classes: %v", err)
	}
	apple := *c
	apple.GPUClasses = slices.Clone(c.GPUClasses)
	for i, g := range apple.GPUClasses {
		if g.Accelerator == domain.AcceleratorApple {
			apple.GPUClasses[i].Models = []string{"Apple M3"}
		}
	}
	if err := apple.Validate(); err == nil {
		t.Error("models on an Apple class were accepted")
	}
}

func TestRuntimeSelectionIncludesDriver(t *testing.T) {
	cat := testutil.Catalog(t)
	for _, tt := range []struct {
		image       string
		accel       domain.AcceleratorKind
		driver, ref string
	}{
		{"pytorch-notebook", domain.AcceleratorCPU, "", "ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0"},
		{"pytorch-notebook", domain.AcceleratorCPU, domain.DriverDocker, "ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0"},
		{"pytorch-notebook", domain.AcceleratorCPU, domain.DriverMacOSNative, "jupyterlab-pytorch-mps"},
		{"pytorch-notebook", domain.AcceleratorNVIDIA, domain.DriverMacOSNative, ""},
		{"pytorch-notebook", domain.AcceleratorNVIDIA, domain.DriverDocker, "ghcr.io/krishnanand20/einsora-pytorch-notebook:0.2.0-cuda"},
		{"pytorch-notebook", domain.AcceleratorCPU, domain.DriverMacOSContainer, ""},
		{"openai-endpoint", domain.AcceleratorNVIDIA, domain.DriverDocker, "vllm/vllm-openai:v0.11.0@sha256:014a95f21c9edf6abe0aea6b07353f96baa4ec291c427bb1176dc7c93a85845c"},
		{"openai-endpoint", domain.AcceleratorNVIDIA, "", "einsora-vllm"},
		{"gguf-endpoint", domain.AcceleratorNVIDIA, domain.DriverDocker, "ghcr.io/krishnanand20/einsora-llama-endpoint:0.1.1-cuda"},
		{"gguf-endpoint", domain.AcceleratorCPU, domain.DriverDocker, "ghcr.io/krishnanand20/einsora-llama-endpoint:0.1.1"},
		{"gguf-endpoint", domain.AcceleratorApple, domain.DriverMacOSNative, "llama-server"},
		{"gguf-endpoint", domain.AcceleratorCPU, domain.DriverMacOSNative, "llama-server"},
		{"gguf-endpoint", domain.AcceleratorApple, domain.DriverDocker, ""},
		{"gguf-endpoint", domain.AcceleratorNVIDIA, domain.DriverMacOSNative, ""},
	} {
		t.Run(tt.image+"/"+string(tt.accel)+"/"+tt.driver, func(t *testing.T) {
			img, _ := cat.Image(tt.image)
			r, ok := img.RuntimeForDriver(tt.accel, tt.driver)
			if ok != (tt.ref != "") || ok && r.Ref != tt.ref {
				t.Fatalf("got %+v, %v; want %q", r, ok, tt.ref)
			}
		})
	}
}

func TestDriverCandidatesCannotBypassModelPolicy(t *testing.T) {
	img := catalog.Image{Kind: domain.KindEndpoint, Runtimes: []catalog.Runtime{
		{Accelerators: []domain.AcceleratorKind{domain.AcceleratorNVIDIA}, Ref: "einsora-vllm", Server: "vllm", ModelFormat: "safetensors", DriverRefs: map[string]string{domain.DriverDocker: "vllm:1"}},
		{Accelerators: []domain.AcceleratorKind{domain.AcceleratorNVIDIA}, Ref: "llama-server", Server: "llama.cpp", ModelFormat: "gguf"},
	}}
	if r, ok := img.LaunchRuntime(domain.AcceleratorNVIDIA, domain.DriverDocker); !ok || r.ModelFormat != "safetensors" {
		t.Fatal("validated vLLM runtime unavailable")
	}
	// Kubernetes selects the first runtime's default ref. If that's one whose format it doesn't
	// serve, it must fail, even though another candidate is safe there.
	img.Runtimes[0], img.Runtimes[1] = img.Runtimes[1], img.Runtimes[0]
	if r, ok := img.LaunchRuntime(domain.AcceleratorNVIDIA, ""); ok || r.ModelFormat != "gguf" {
		t.Fatal("Kubernetes was given a GGUF runtime")
	}
	for _, driver := range []string{domain.DriverDocker, domain.DriverMacOSNative, domain.DriverSim} {
		img.Runtimes[0].Accelerators = []domain.AcceleratorKind{domain.AcceleratorCPU}
		if r, ok := img.LaunchRuntime(domain.AcceleratorCPU, driver); !ok || r.Server != "llama.cpp" {
			t.Errorf("%s doesn't serve GGUF", driver)
		}
	}
}

func TestLegacyDockerContainerRefStillResolves(t *testing.T) {
	img := catalog.Image{Kind: domain.KindEndpoint, Runtimes: []catalog.Runtime{{Accelerators: []domain.AcceleratorKind{domain.AcceleratorNVIDIA}, Ref: "einsora-vllm", ContainerRef: "registry.test/vllm:1", ModelFormat: "safetensors"}}}
	if r, ok := img.RuntimeForDriver(domain.AcceleratorNVIDIA, domain.DriverDocker); !ok || r.Ref != "registry.test/vllm:1" {
		t.Fatal("legacy Docker catalog stopped working")
	}
	if r, _ := img.RuntimeFor(domain.AcceleratorNVIDIA); r.Ref != "einsora-vllm" {
		t.Fatal("agent selection changed the default runtime")
	}
}

func TestDriverRefValidation(t *testing.T) {
	for _, refs := range []map[string]string{{"typo": "env"}, {domain.DriverMacOSNative: " "}, {domain.DriverLibvirt: "env"}} {
		cat := *testutil.Catalog(t)
		cat.Images = append([]catalog.Image(nil), cat.Images...)
		i := slices.IndexFunc(cat.Images, func(img catalog.Image) bool { return img.ID == "pytorch-notebook" })
		img := cat.Images[i]
		img.Runtimes = append([]catalog.Runtime(nil), img.Runtimes...)
		img.Runtimes[0].DriverRefs = refs
		cat.Images[i] = img
		if err := cat.Validate(); err == nil {
			t.Errorf("accepted invalid driver refs: %v", refs)
		}
	}
}
