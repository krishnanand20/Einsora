package main

import (
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// Moving back from the CLI (ADR-0039): by name, with the API's answer when it can't, and lists say
// what's moving back.
func TestCLIMoveBack(t *testing.T) {
	h := newCLIHarness(t)
	h.must("launch", "notebook", "nb", "-image", "pytorch-notebook", "-class", "l40s-48gb")
	h.reconcile()
	if _, err := h.run("", "move-back", "nb"); err == nil || !strings.Contains(err.Error(), "it already runs on the class it asked for, l40s-48gb") {
		t.Errorf("einsora move-back nb = %v; want the API's reason", err)
	}
	if _, err := h.run("", "move-back"); err == nil || !strings.Contains(err.Error(), "usage: einsora move-back <workload>") {
		t.Errorf("einsora move-back = %v; want its usage", err)
	}
	for w, want := range map[*client.Workload]string{
		{Name: "llm", ReplicaOf: "e", Replica: 3, Replaces: "r"}: "llm (replica 3, moving back)",
		{Name: "llm", Replicas: 2, Restarting: true}:             "llm (2 replicas, moving back)",
		{Name: "nb", Restarting: true}:                           "nb (moving back)",
		{Name: "nb"}:                                             "nb",
	} {
		if got := nameShown(*w); got != want {
			t.Errorf("nameShown(%+v) = %q; want %q", *w, got, want)
		}
	}
}
