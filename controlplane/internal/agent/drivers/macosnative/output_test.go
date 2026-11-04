//go:build darwin

package macosnative

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

var _ agent.OutputReader = (*Driver)(nil)

// ReadOutput reads a workload's log files from an offset, names each file by its inode, and never
// follows a symlink.
func TestReadOutput(t *testing.T) {
	d, _ := newDriver(t)
	ctx := context.Background()
	id := uuid.New()
	if _, _, _, err := d.ReadOutput(ctx, id, domain.StreamStdout, 0, 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("before it ran: %v, want not exist", err)
	}
	logs := filepath.Join(d.dir(id), "logs")
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "stdout.log"), []byte("hello\nworld\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, source, size, err := d.ReadOutput(ctx, id, domain.StreamStdout, 6, 3)
	if err != nil || string(data) != "wor" || size != 12 || source == "" {
		t.Fatalf("ReadOutput = %q, %q, %d, %v", data, source, size, err)
	}
	if data, again, _, _ := d.ReadOutput(ctx, id, domain.StreamStdout, 12, 3); len(data) != 0 || again != source {
		t.Errorf("at the end: %q, source %q; want nothing, from the same source", data, again)
	}

	// A replaced file is a new source.
	if err := os.Remove(filepath.Join(logs, "stdout.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "stdout.log"), []byte("again\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, replaced, _, err := d.ReadOutput(ctx, id, domain.StreamStdout, 0, 10); err != nil || replaced == source {
		t.Errorf("a replaced file's source = %q (was %q), %v", replaced, source, err)
	}

	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("not output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(logs, "stderr.log")); err != nil {
		t.Fatal(err)
	}
	if data, _, _, err := d.ReadOutput(ctx, id, domain.StreamStderr, 0, 100); err == nil {
		t.Errorf("followed a symlink: %q", data)
	}
	if _, _, _, err := d.ReadOutput(ctx, id, domain.StreamEinsora, 0, 100); err == nil {
		t.Error("read a stream drivers don't have")
	}
}

func TestMissingStartedOutputIsAnError(t *testing.T) {
	d, _ := newDriver(t)
	ctx := context.Background()
	w := notebook(1)
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Remove(ctx, w.ID) })
	status(t, d, w.ID, ready)
	if err := os.Remove(filepath.Join(d.dir(w.ID), "logs", "stdout.log")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 100); err == nil {
		t.Fatal("missing started output was treated as an empty stream")
	}
	w.Attempt++
	if err := d.Run(ctx, w); err == nil {
		t.Fatal("a new admission recreated missing committed output")
	}

}

type outputSink struct{}

func (outputSink) Sync(context.Context, protocol.SyncRequest) (protocol.SyncResponse, error) {
	return protocol.SyncResponse{}, nil
}
func (outputSink) Output(_ context.Context, req protocol.OutputRequest) (protocol.OutputResponse, error) {
	var out protocol.OutputResponse
	for _, c := range req.Chunks {
		out.Streams = append(out.Streams, protocol.OutputCursor{ID: c.ID, Stream: c.Stream, Source: c.Source, Next: c.Offset + int64(len(c.Data))})
	}
	return out, nil
}
func TestAgentCanDeleteBeforeNativeProcessStarts(t *testing.T) {
	d, _ := newDriver(t)
	ctx := context.Background()
	w := notebook(1)
	// Force a real preparation path which never creates a process (the fixture's uv is false).
	lock, _ := envs.ReadFile("envs/" + runtimeRef + ".txt")
	_, env := d.envDir(runtimeRef, lock)
	if err := os.Remove(filepath.Join(env, ".einsora-ready")); err != nil {
		t.Fatal(err)
	}
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	a := agent.New(outputSink{}, []agent.Driver{d}, nil, "test", slog.New(slog.DiscardHandler))
	w.Mode = protocol.ModeRemove
	if !a.Apply(ctx, []protocol.Desired{w}) {
		t.Fatal("could not apply removal")
	}
	all, err := d.Statuses(ctx)
	if err != nil || len(all) != 0 {
		t.Fatalf("never-started workload could not be deleted: %+v %v", all, err)
	}
}
