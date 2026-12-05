package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The owner reads and exports their team's activity log (ADR-0031).
func TestCLIActivity(t *testing.T) {
	h, _ := newLocalCLIHarness(t)
	h.must("teams", "create", "cs101")
	h.must("teams", "create", "cs102")
	out := h.must("activity")
	if !strings.Contains(out, "team.create") || !strings.Contains(out, "cs102") || !strings.Contains(out, "201") {
		t.Errorf("activity:\n%s", out)
	}
	if out := h.must("activity", "-limit", "1"); !strings.Contains(out, "cs102") || strings.Contains(out, "cs101") ||
		!strings.Contains(out, "Older entries: einsora activity -before") {
		t.Errorf("activity -limit 1:\n%s", out)
	}
	if out := h.must("activity", "-json"); !strings.HasPrefix(strings.TrimSpace(out), "{") || !strings.Contains(out, `"request_id"`) {
		t.Errorf("activity -json:\n%s", out)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "log.json")
	if out := h.must("activity", "export", "-o", path); !strings.Contains(out, "wrote "+path) {
		t.Errorf("activity export:\n%s", out)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the export file = %v, %v; want owner-only", info, err)
	}
	b, _ := os.ReadFile(path) //nolint:gosec // the test's own temporary file
	if !strings.Contains(string(b), `"format": "einsora.activity-export/v1"`) && !strings.Contains(string(b), `"format":"einsora.activity-export/v1"`) {
		t.Errorf("the export file: %s", b)
	}
	if _, err := h.run("", "activity", "export", "-o", path); err == nil {
		t.Error("an export replaced a file without -f")
	}
	for _, args := range [][]string{{"activity", "-limit", "x"}, {"activity", "list"}, {"activity", "export", "-from", "soon"}} {
		if _, err := h.run("", args...); err == nil {
			t.Errorf("einsora %s succeeded", strings.Join(args, " "))
		}
	}
}
