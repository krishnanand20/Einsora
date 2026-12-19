package api_test

import (
	"net/http"
	"strings"
	"testing"
)

// Moving back from a fallback over the API (ADR-0039): its own route, which takes an
// Idempotency-Key, answers why it can't, is hidden from other teams, and is in the activity log.
func TestMoveBackRoute(t *testing.T) {
	h := newHandler(t)
	_, created := call(t, h, "POST", "/v1/workloads", "acme", endpointBody)
	id := created["id"].(string)
	if code, _ := call(t, h, "POST", "/v1/workloads/"+id+"/move-back", "globex", ""); code != http.StatusNotFound {
		t.Errorf("another team moving it back: %d; want 404", code)
	}
	rec, body := send(t, h, "POST", "/v1/workloads/"+id+"/move-back", "acme", "", "move-1", "")
	msg, _ := body["error"].(map[string]any)["message"].(string)
	if rec.Code != http.StatusConflict || !strings.Contains(msg, "only a workload provisioning or running on a fallback can be moved back") {
		t.Errorf("moving back a waiting endpoint: %d %v; want 409, saying why", rec.Code, body)
	}
	_, log := call(t, h, "GET", "/v1/activity", "acme", "")
	found := false
	for _, item := range log["items"].([]any) {
		e := item.(map[string]any)
		found = found || e["action"] == "workload.move_back" && e["target"] == id && e["status"] == float64(http.StatusConflict)
	}
	if !found {
		t.Errorf("activity = %v; want the refused move back", log)
	}
}
