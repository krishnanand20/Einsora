package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/devseed"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store/sqlitestore"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func TestEnrollmentOperatorCLI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := filepath.Join(dir, "einsora.db")
	for k, v := range map[string]string{"EINSORA_ENV": "dev", "EINSORA_AUTH_MODE": "dev", "EINSORA_CLUSTER_BACKEND": "agent", "EINSORA_DATABASE_URL": "sqlite:" + db, "EINSORA_AGENT_LISTEN_ADDR": "127.0.0.1:8443", "EINSORA_AGENT_URL": "https://127.0.0.1:8443", "EINSORA_AGENT_CA_DIR": filepath.Join(dir, "ca"), "EINSORA_LOG_FILE": ""} {
		t.Setenv(k, v)
	}
	st, err := sqlitestore.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err = devseed.Seed(ctx, st, testutil.Catalog(t), time.Now()); err != nil {
		t.Fatal(err)
	}
	st.Close()
	var out bytes.Buffer
	if err = runEnrollmentToken(ctx, []string{"-name", "cmd-worker", "-tenant", "internal"}, &out); err != nil {
		t.Fatal(err)
	}
	var created struct {
		ID        string `json:"id"`
		Token     string `json:"token"`
		ServerURL string `json:"server_url"`
		CASHA256  string `json:"ca_sha256"`
	}
	if err = json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if len(created.Token) != 47 || len(created.CASHA256) != 64 || created.ServerURL != "https://127.0.0.1:8443" {
		t.Fatal("token command omitted bootstrap information")
	}
	out.Reset()
	if err = runEnrollmentToken(ctx, []string{"-list", "-tenant", "internal"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cmd-worker") || strings.Contains(out.String(), created.Token) {
		t.Fatal("list omitted enrollment or exposed raw token")
	}
	if err = runEnrollmentToken(ctx, []string{"-revoke", created.ID, "-tenant", "acme"}, &out); !domain.IsNotFound(err) {
		t.Fatalf("cross-tenant CLI revocation: %v", err)
	}
	if err = runEnrollmentToken(ctx, []string{"-revoke", created.ID, "-tenant", "internal"}, &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err = runEnrollmentToken(ctx, []string{"-list", "-tenant", "internal"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "revoked") {
		t.Fatal("revocation was not persisted")
	}
	if err = runEnrollmentToken(ctx, []string{"-name", "worker", "-list"}, &out); err == nil {
		t.Fatal("ambiguous operator command accepted")
	}
}
