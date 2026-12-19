package api

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

var updateFields = flag.Bool("update", false, "rewrite testdata/response-fields.json")

// responseShapes are the API's answers the Python SDK reads, by the SDK's name for each
// (sdk/python/src/einsora/types.py; ADR-0042). Where a list and a create answer differ, it's the
// create answer, which has every field.
var responseShapes = map[string]any{
	"Me":               meView{},
	"Region":           regionView{},
	"GPUClass":         gpuClassView{},
	"Runtime":          runtimeView{},
	"Image":            imageView{},
	"Catalog":          catalogView{},
	"Workload":         workloadView{},
	"Event":            eventView{},
	"OutputChunk":      outputChunkView{},
	"OutputPage":       outputPageView{},
	"Access":           accessView{},
	"Machine":          machineView{},
	"Accelerator":      domain.Accelerator{},
	"AgentCertificate": machineCertificateView{},
	"EndpointKey":      createdEndpointKeyView{},
	"Team":             teamView{},
	"Member":           memberView{},
	"Invite":           createdInviteView{},
	"TeamLimit":        teamLimitView{},
	"YourLimit":        yourLimitView{},
	"Quota":            quotaView{},
	"AccountLimit":     accountLimitView{},
	"Quotas":           quotasView{},
	"UsageRow":         usageRowView{},
	"UsageReport":      usageReportView[usageRowView]{},
	"TeamUsage":        teamUsageView{},
	"TeamsUsageReport": usageReportView[teamUsageView]{},
	"RequestsRow":      inferenceRowView{},
	"RequestsReport":   usageReportView[inferenceRowView]{},
	"ActivityEntry":    activityView{},
	"ActivityPage":     activityPageView{},
}

// TestResponseFields keeps testdata/response-fields.json, every JSON field of every answer the
// Python SDK reads, up to date. The SDK's tests check its types against it, so a field added here
// fails them until the SDK has it too, even one `einsora dev` never sends (ADR-0042). After
// changing a response, run go test ./internal/api -run TestResponseFields -update.
func TestResponseFields(t *testing.T) {
	got := map[string][]string{}
	for name, v := range responseShapes {
		got[name] = jsonFields(reflect.TypeOf(v))
	}
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	path := filepath.Join("testdata", "response-fields.json")
	if *updateFields {
		if err := os.WriteFile(path, b, 0o644); err != nil { //nolint:gosec // a test fixture checked into the repository
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(want, b) {
		t.Errorf("%s is out of date (%v): run go test ./internal/api -run TestResponseFields -update, "+
			"then give the Python SDK's types (sdk/python/src/einsora/types.py) the same fields", path, err)
	}
}

// jsonFields are the names t's JSON has, sorted: a struct embedded without a tag adds its own.
func jsonFields(t reflect.Type) []string {
	var out []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case f.Anonymous && name == "":
			out = append(out, jsonFields(f.Type)...)
		case name == "-", !f.IsExported():
		case name == "":
			out = append(out, f.Name)
		default:
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}
