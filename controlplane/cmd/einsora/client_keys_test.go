package main

import (
	"context"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// Endpoint keys from the CLI (ADR-0032): made for a named endpoint, shown once on stdout, listed
// without their value, limited, and revoked.
func TestCLIEndpointKeys(t *testing.T) {
	h, svc := newLocalCLIHarness(t)
	ctx := context.Background()
	session, err := svc.Login(ctx, "owner@example.com", cliPassword, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.PrincipalForSession(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateWorkload(ctx, p, service.CreateWorkloadInput{Name: "llm", Kind: domain.KindEndpoint, ImageID: "openai-endpoint",
		GPUClass: "l40s-48gb", GPUCount: 1, ModelURI: "hf://Qwen/Qwen2.5-0.5B-Instruct"}); err != nil {
		t.Fatal(err)
	}
	key, err := runClientOut(t, "keys", "create", "llm", "-name", "my app", "-expires-days", "30", "-rpm", "30")
	key = strings.TrimSpace(key)
	if err != nil || !strings.HasPrefix(key, domain.EndpointKeyPrefix) || strings.Contains(key, "\n") {
		t.Fatalf("keys create: %q, %v; want the key alone on stdout", key, err)
	}
	out := h.must("keys", "llm")
	if !strings.Contains(out, "my app") || !strings.Contains(out, key[:8]+"…") || strings.Contains(out, key) || !strings.Contains(out, "owner@example.com") ||
		!strings.Contains(out, "30/min") {
		t.Errorf("keys:\n%s", out)
	}
	id := strings.Fields(strings.Split(out, "\n")[1])[0]
	// Rate limits (ADR-0034).
	if out := h.must("keys", "limit", "llm", id, "0"); !strings.Contains(out, "no rate limit") {
		t.Errorf("keys limit 0:\n%s", out)
	}
	if out := h.must("keys", "llm"); !strings.Contains(out, "none") || strings.Contains(out, "30/min") {
		t.Errorf("after lifting the limit:\n%s", out)
	}
	if out := h.must("keys", "limit", "llm", id, "600"); !strings.Contains(out, "600 requests a minute") {
		t.Errorf("keys limit 600:\n%s", out)
	}
	for _, n := range []string{"many", "-1", "100001"} {
		if _, err := h.run("", "keys", "limit", "llm", id, n); err == nil {
			t.Errorf("keys limit %s succeeded", n)
		}
	}
	if out := h.must("keys", "revoke", "llm", id); !strings.Contains(out, "Revoked") {
		t.Errorf("keys revoke:\n%s", out)
	}
	if out := h.must("keys", "llm"); strings.Contains(out, "  -  ") {
		t.Errorf("a revoked key shows no revocation:\n%s", out)
	}
	for _, args := range [][]string{{"keys"}, {"keys", "create", "llm"}, {"keys", "revoke", "llm", "x"}, {"keys", "limit", "llm"}, {"keys", "nope"}} {
		if _, err := h.run("", args...); err == nil {
			t.Errorf("einsora %s succeeded", strings.Join(args, " "))
		}
	}
}
