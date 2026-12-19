package backup

import (
	"context"
	"io"
	"time"
)

// WriteAt writes a backup of tables as they are at an older schema version, as an older einsora would.
func WriteAt(ctx context.Context, src Source, w io.Writer, now time.Time, schema int64, tables []Table) (Manifest, error) {
	return write(ctx, src, w, "older", now, schema, tables)
}
