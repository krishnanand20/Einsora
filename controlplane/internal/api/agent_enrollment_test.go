package api_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/api"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func TestAgentEnrollmentAPIAndTenantIsolation(t *testing.T) {
	st := testutil.SeededStore(t)
	ca, err := agentidentity.New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := service.New(st, testutil.Catalog(t), nil).WithAgentEnrollment(ca, "https://lab.example", domain.RegionLocal)
	if err != nil {
		t.Fatal(err)
	}
	h := api.New(svc, auth.Dev{}, slog.New(slog.DiscardHandler), st.Ping).Handler()
	code, created := call(t, h, "POST", "/v1/agent-enrollments", "internal", `{"name":"remote"}`)
	if code != 201 {
		t.Fatalf("create enrollment: %d %v", code, created)
	}
	for _, bad := range []string{`{"name":"other","owner":"acme"}`, `{"name":"other","region":"elsewhere"}`, `{"name":"Bad Name"}`} {
		if code, _ := call(t, h, "POST", "/v1/agent-enrollments", "internal", bad); code != 400 {
			t.Fatal("invalid enrollment accepted")
		}
	}
	id := created["id"].(string)
	if code, list := call(t, h, "GET", "/v1/agent-enrollments", "acme", ""); code != 200 || len(list["items"].([]any)) != 0 {
		t.Fatal("enrollments leaked to another tenant")
	}
	if code, list := call(t, h, "GET", "/v1/agent-enrollments", "internal", ""); code != 200 || list["enabled"] != true || list["region"] != "local" {
		t.Fatal("regional listener settings missing")
	}
	if code, list := call(t, h, "GET", "/v1/agent-enrollments", "internal", ""); code != 200 || strings.Contains(strings.TrimSpace(enrollmentJSON(t, list)), created["token"].(string)) || strings.Contains(enrollmentJSON(t, list), "token_hash") {
		t.Fatal("list exposed enrollment secret")
	}
	if code, _ := call(t, h, "DELETE", "/v1/agent-enrollments/"+id, "acme", ""); code != 404 {
		t.Fatal("cross-tenant token revocation was not 404")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := svc.EnrollAgent(context.Background(), created["token"].(string), agentidentity.EnrollmentRequest{CSR: csr, OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if code, machine := call(t, h, "GET", "/v1/machines/"+enrolled.MachineID.String(), "internal", ""); code != 200 {
		t.Fatal("owner cannot read certificate metadata")
	} else if certificate, ok := machine["agent_certificate"].(map[string]any); !ok || certificate["status"] != "active" || certificate["expires_at"] == nil || len(certificate) != 2 {
		t.Fatal("machine certificate view must contain only lifecycle metadata")
	}
	if code, _ := call(t, h, "GET", "/v1/machines/"+enrolled.MachineID.String(), "acme", ""); code != 404 {
		t.Fatal("certificate metadata leaked across tenants")
	}
	if code, _ := call(t, h, "POST", "/v1/machines/"+enrolled.MachineID.String()+"/revoke-agent", "acme", ""); code != 404 {
		t.Fatal("cross-tenant machine revocation was not 404")
	}
	if code, _ := call(t, h, "POST", "/v1/agent-enrollments", "acme", `{"machine_id":"`+enrolled.MachineID.String()+`"}`); code != 404 {
		t.Fatal("cross-tenant renewal was not 404")
	}
	if code, _ := call(t, h, "POST", "/v1/machines/"+enrolled.MachineID.String()+"/revoke-agent", "internal", ""); code != http.StatusOK {
		t.Fatal("owner cannot revoke machine")
	}
	if _, machine := call(t, h, "GET", "/v1/machines/"+enrolled.MachineID.String(), "internal", ""); machine["agent_certificate"].(map[string]any)["status"] != "revoked" || machine["agent_certificate"].(map[string]any)["revoked_at"] == nil || machine["status"] != "offline" {
		t.Fatal("revocation is not visible in machine metadata")
	}
	if code, _ := call(t, h, "DELETE", "/v1/agent-enrollments/"+id, "internal", ""); code != http.StatusOK {
		t.Fatal("owner cannot revoke enrollment")
	}
}

func TestDisabledAgentEnrollmentSettings(t *testing.T) {
	if code, list := call(t, newHandler(t), "GET", "/v1/agent-enrollments", "acme", ""); code != 200 || list["enabled"] != false || list["region"] != nil || len(list["items"].([]any)) != 0 {
		t.Fatal("disabled enrollment settings are not explicit")
	}
}

func enrollmentJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
