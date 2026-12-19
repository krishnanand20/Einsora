package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
)

// Endpoint replicas over the API (ADR-0038): launched with replicas, listed with their endpoint,
// scaled through it with an Idempotency-Key, recorded in the activity log, and hidden from other teams.
func TestEndpointReplicas(t *testing.T) {
	h := newHandler(t)
	body := strings.Replace(endpointBody, `"gpu_count":1`, `"gpu_count":1,"replicas":2`, 1)
	code, created := call(t, h, "POST", "/v1/workloads", "acme", body)
	if code != http.StatusCreated || created["replicas"] != float64(2) || created["replica_of"] != nil {
		t.Fatalf("launch: %d %v; want an endpoint of 2 replicas", code, created)
	}
	id := created["id"].(string)
	_, list := call(t, h, "GET", "/v1/workloads", "acme", "")
	var replica map[string]any
	for _, item := range list["items"].([]any) {
		if w := item.(map[string]any); w["replica_of"] == id {
			replica = w
		}
	}
	if replica == nil || replica["replica"] != float64(2) || replica["name"] != "llm" || replica["replicas"] != nil {
		t.Fatalf("workloads = %v; want replica 2 of the endpoint listed with it", list)
	}
	rid := replica["id"].(string)

	if rec, body := send(t, h, "POST", "/v1/workloads/"+rid+"/scale", "acme", "", "", `{"replicas":1}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(body["error"].(map[string]any)["message"].(string), id) {
		t.Errorf("scaling a replica: %d %v; want 400, naming its endpoint", rec.Code, body)
	}
	for _, bad := range []string{`{"replicas":0}`, `{"replicas":"2"}`, `{"replicas":2,"extra":1}`} {
		if code, body := call(t, h, "POST", "/v1/workloads/"+id+"/scale", "acme", bad); code != http.StatusBadRequest {
			t.Errorf("scale %s: %d %v; want 400", bad, code, body)
		}
	}
	for _, target := range []string{id, rid} {
		if code, _ := call(t, h, "POST", "/v1/workloads/"+target+"/scale", "globex", `{"replicas":1}`); code != http.StatusNotFound {
			t.Errorf("another team scaling: %d; want 404", code)
		}
	}
	rec, scaled := send(t, h, "POST", "/v1/workloads/"+id+"/scale", "acme", "", "scale-1", `{"replicas":1}`)
	if rec.Code != http.StatusAccepted || scaled["replicas"] != float64(1) {
		t.Fatalf("scale to 1: %d %v", rec.Code, scaled)
	}
	again, _ := send(t, h, "POST", "/v1/workloads/"+id+"/scale", "acme", "", "scale-1", `{"replicas":1}`)
	if again.Code != http.StatusAccepted || again.Header().Get(api.ReplayedHeader) != "true" {
		t.Errorf("scale sent again with its key: %d %v; want the first answer, replayed", again.Code, again.Header())
	}
	_, log := call(t, h, "GET", "/v1/activity", "acme", "")
	found := false
	for _, item := range log["items"].([]any) {
		e := item.(map[string]any)
		found = found || e["action"] == "workload.scale" && e["target"] == id && e["detail"] == `"llm" to 1 replica(s)`
	}
	if !found {
		t.Errorf("activity = %v; want the scale, with what it set", log)
	}
}
