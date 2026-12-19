package main

import (
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// Lists say which failed replicas restart on their own (ADR-0040).
func TestCLIRestartsOnItsOwn(t *testing.T) {
	at := time.Date(2026, 3, 1, 10, 0, 20, 0, time.UTC)
	for w, want := range map[*client.Workload]string{
		{Name: "llm", ReplicaOf: "e", Replica: 2, Restarts: 1, RestartAt: &at}: "llm (replica 2, restarts on its own)",
		{Name: "llm", Restarts: 5}: "llm",
	} {
		if got := nameShown(*w); got != want {
			t.Errorf("nameShown(%+v) = %q; want %q", *w, got, want)
		}
	}
}
