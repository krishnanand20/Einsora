//go:build unix

package pythonruntime

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// An endpoint's worker writes its status file from inside its sandbox: only fixed codes and a count come
// out of it, whatever it holds, and reading it never follows a link or waits.
func TestWorkerStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	for _, tt := range []struct {
		name, content string
		exited        bool
		code          protocol.Code
		downloaded    int64
	}{
		{"downloading", `{"stage":"fetching","code":"","downloaded":4096}`, false, protocol.CodeFetchingModel, 4096},
		{"a worker from before the count", `{"stage":"fetching","code":""}`, false, protocol.CodeFetchingModel, 0},
		{"checking", `{"stage":"validating","code":"","downloaded":4096}`, false, protocol.CodeValidatingModel, 0},
		{"loading", `{"stage":"loading","code":""}`, false, protocol.CodeLoadingModel, 0},
		{"less than nothing", `{"stage":"fetching","downloaded":-5}`, false, protocol.CodeFetchingModel, 0},
		{"made up", `{"stage":"rm -rf /","code":"rm -rf /"}`, false, protocol.CodeFetchingModel, 0},
		{"not JSON", `stage`, false, protocol.CodeFetchingModel, 0},
		{"another type", `{"stage":"loading","downloaded":"all"}`, false, protocol.CodeFetchingModel, 0},
		{"too long", `{"stage":"loading","padding":"` + strings.Repeat("x", 5000) + `"}`, false, protocol.CodeFetchingModel, 0},
		{"rejected", `{"stage":"failed","code":"model-rejected","downloaded":7}`, true, protocol.CodeModelRejected, 0},
		{"exited, made up", `{"stage":"failed","code":"rm -rf /"}`, true, protocol.CodeExited, 0},
		{"exited, not JSON", ``, true, protocol.CodeExited, 0},
	} {
		if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, downloaded := WorkerStatus(path, tt.exited); code != tt.code || downloaded != tt.downloaded {
			t.Errorf("%s: %q, %d; want %q, %d", tt.name, code, downloaded, tt.code, tt.downloaded)
		}
	}

	real := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(real, []byte(`{"stage":"loading"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, odd := range []string{link, pipe, t.TempDir(), filepath.Join(t.TempDir(), "missing")} {
		if code, _ := WorkerStatus(odd, false); code != protocol.CodeFetchingModel {
			t.Errorf("%s was read: %q", odd, code)
		}
	}
}
