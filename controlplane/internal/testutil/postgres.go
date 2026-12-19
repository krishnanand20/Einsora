package testutil

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PostgresURL is a URL for a new, empty schema in the test database (EINSORA_TEST_DATABASE_URL),
// dropped when the test ends, so tests can't see each other's tables. Without that variable the
// test is skipped (make test-cp-pg sets it; so does CI).
func PostgresURL(t testing.TB) string {
	t.Helper()
	base := os.Getenv("EINSORA_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set EINSORA_TEST_DATABASE_URL to run the Postgres tests (make test-cp-pg)")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close(ctx)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "search_path=" + schema
}
