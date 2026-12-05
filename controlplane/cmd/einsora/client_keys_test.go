package main

import (
	"context"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// Endpoint keys from the CLI (ADR-0032): made for a named endpoint, shown once on stdout, listed
// without their value, and revoked.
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
	key, err := runClientOut(t, "keys", "create", "llm", "-name", "my app", "-expires-days", "30")
	key = strings.TrimSpace(key)
	if err != nil || !strings.HasPrefix(key, domain.EndpointKeyPrefix) || strings.Contains(key, "\n") {
		t.Fatalf("keys create: %q, %v; want the key alone on stdout", key, err)
	}
	out := h.must("keys", "llm")
	if !strings.Contains(out, "my app") || !strings.Contains(out, key[:8]+"…") || strings.Contains(out, key) || !strings.Contains(out, "owner@example.com") {
		t.Errorf("keys:\n%s", out)
	}
	id := strings.Fields(strings.Split(out, "\n")[1])[0]
	if out := h.must("keys", "revoke", "llm", id); !strings.Contains(out, "Revoked") {
		t.Errorf("keys revoke:\n%s", out)
	}
	if out := h.must("keys", "llm"); strings.Contains(out, "  -\n") {
		t.Errorf("a revoked key shows no revocation:\n%s", out)
	}
	for _, args := range [][]string{{"keys"}, {"keys", "create", "llm"}, {"keys", "revoke", "llm", "x"}, {"keys", "nope"}} {
		if _, err := h.run("", args...); err == nil {
			t.Errorf("einsora %s succeeded", strings.Join(args, " "))
		}
	}
}
