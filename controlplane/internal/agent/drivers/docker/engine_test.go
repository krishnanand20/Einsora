package docker

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestLocalEngineDoesNotFollowRedirectsOrUseRemoteHosts(t *testing.T) {
	var contacted atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { contacted.Store(true) }))
	defer remote.Close()
	dir, err := os.MkdirTemp("/tmp", "tde")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	local := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, remote.URL, http.StatusTemporaryRedirect)
	}))
	local.Listener = listener
	local.Start()
	defer local.Close()
	e := localEngine(path)
	defer e.close()
	if _, err := e.detect(context.Background()); err == nil {
		t.Error("accepted redirected Engine API response")
	}
	if contacted.Load() {
		t.Error("Docker API followed a redirect away from its Unix socket")
	}
}

// The fake Engine above sends back Go values, so it can't catch a field typed differently from
// Docker's. This is a real inspect answer from Docker Engine 29.1.3 (its Env removed): every
// field the protection check reads must decode as Docker sends it.
func TestInspectDecodesARealDockerAnswer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "inspect-docker-29.json"))
	if err != nil {
		t.Fatal(err)
	}
	var info containerInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decode Docker's inspect answer: %v", err)
	}
	h := info.HostConfig
	if h.LogConfig.Type != "json-file" || h.LogConfig.Config["max-size"] != "16m" || h.RestartPolicy.Name != "no" ||
		h.Runtime != "runc" || h.Memory != 1<<30 || h.MemorySwap != 1<<30 || h.PidsLimit != 512 || h.NanoCpus != 2_000_000_000 ||
		!h.ReadonlyRootfs || !h.Init || h.AutoRemove || h.Privileged || h.IpcMode != "private" || len(h.Mounts) != 3 || len(h.DeviceRequests) != 0 {
		t.Fatalf("decoded host config = %+v", h)
	}
	if info.Config.User != "501:111" || info.Config.Labels[specLabel] == "" || info.State.Running {
		t.Fatalf("decoded container = %+v", info)
	}
}
