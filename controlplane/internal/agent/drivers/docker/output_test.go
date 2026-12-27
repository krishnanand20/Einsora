package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

var _ agent.OutputReader = (*Driver)(nil)
var _ agent.OutputWindowReader = (*Driver)(nil)

type testOutputLine struct {
	stream      byte
	stamp, text string
}
type outputSink struct{}

func (outputSink) Sync(context.Context, protocol.SyncRequest) (protocol.SyncResponse, error) {
	return protocol.SyncResponse{}, nil
}
func (outputSink) Output(_ context.Context, r protocol.OutputRequest) (protocol.OutputResponse, error) {
	var out protocol.OutputResponse
	for _, c := range r.Chunks {
		out.Streams = append(out.Streams, protocol.OutputCursor{ID: c.ID, Stream: c.Stream, Source: c.Source, Next: c.Offset + int64(len(c.Data))})
	}
	return out, nil
}

func TestDockerOutputDemultiplexesAndRecoversWithoutReplay(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	ctx := context.Background()
	w := desired()
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	st, _, _ := d.read(w.ID)
	a := testOutputLine{1, "2026-11-04T12:00:00.000000001Z", "hello\n"}
	b := testOutputLine{2, a.stamp, "stderr https://example.test/?token=fixture\n"}
	f.mu.Lock()
	f.containers[d.name(st)].output = []testOutputLine{{1, a.stamp, "bootstrap\n"}, {2, a.stamp, "bootstrap\n"}, a, b, a}
	f.mu.Unlock()
	first, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 1000)
	if err != nil || string(first.Data) != "hello\nhello\n" || first.Offset != 0 || !first.Discontinuity {
		t.Fatalf("stdout: %+v %v", first, err)
	}
	stderr, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStderr, 0, 1000)
	if err != nil || string(stderr.Data) != b.text {
		t.Fatalf("stderr: %+v %v", stderr, err)
	}
	// Duplicate timestamps and even identical messages do not repeat after a restart.
	d.Close()
	again, err := newDriver(d.opts, d.engine, d.check, d.uid, d.gid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	next := testOutputLine{1, "2026-11-04T12:00:00.000000002Z", "new output\n"}
	f.mu.Lock()
	f.containers[d.name(st)].output = append(f.containers[d.name(st)].output, next)
	f.mu.Unlock()
	got, err := again.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, first.Size, 1000)
	if err != nil || string(got.Data) != next.text || got.Source != first.Source || got.Discontinuity {
		t.Fatalf("recovery: %+v %v", got, err)
	}
	// If Docker discarded the resume anchor, its unknown-size gap must be visible.
	f.mu.Lock()
	f.containers[d.name(st)].output = []testOutputLine{{1, "2026-11-04T12:01:00Z", "partial fixture value\n"}, {1, "2026-11-04T12:01:01Z", "after rotation\n"}}
	f.mu.Unlock()
	rotated, err := again.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, got.Size, 1000)
	if err != nil || string(rotated.Data) != "after rotation\n" || !rotated.Discontinuity || rotated.Offset != got.Size {
		t.Fatalf("rotation: %+v %v", rotated, err)
	}
}

func TestDockerOutputPreservesOldAttemptAndRefusesForeignContainers(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	ctx := context.Background()
	w := desired()
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	old, _, _ := d.read(w.ID)
	f.mu.Lock()
	f.containers[d.name(old)].output = []testOutputLine{{1, "2026-11-04T11:59:59Z", "bootstrap\n"}, {1, "2026-11-04T12:00:00Z", "last old output\n"}}
	f.mu.Unlock()
	if err := d.Stop(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isStopped)
	w.Attempt++
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	now, _, _ := d.read(w.ID)
	f.mu.Lock()
	f.containers[d.name(now)].output = []testOutputLine{{1, "2026-11-04T12:02:00Z", "bootstrap\n"}, {1, "2026-11-04T12:02:01Z", "new attempt\n"}}
	f.mu.Unlock()
	got, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 1000)
	next, nextErr := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, int64(len(got.Data)), 1000)
	if err != nil || nextErr != nil || string(got.Data)+string(next.Data) != "last old output\nnew attempt\n" {
		t.Fatalf("lost attempt output: %+v %v", got, err)
	}
	f.mu.Lock()
	f.containers[d.name(now)].info.Config.Labels[specLabel] = "foreign"
	f.mu.Unlock()
	if _, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 1000); err == nil {
		t.Fatal("read a container that no longer matched its saved ownership")
	}
}

func TestDockerOutputDoesNotFollowLinksOrExposeUncommittedTail(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	ctx := context.Background()
	w := desired()
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	if _, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 100); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d.dir(w.ID), "logs", "stdout.log")
	if err := os.WriteFile(path, []byte("uncommitted tail"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 100)
	if err != nil || len(got.Data) != 0 {
		t.Fatalf("uncommitted output escaped: %+v %v", got, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "unrelated.txt")
	if err := os.WriteFile(target, []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 100); err == nil {
		t.Fatal("followed an output symlink")
	}
}

func TestEngineRejectsMalformedOutputFrames(t *testing.T) {
	for _, data := range []string{"short", string([]byte{9, 0, 0, 0, 0, 0, 0, 1}) + "x", string([]byte{1, 0, 0, 0, 127, 255, 255, 255})} {
		// The HTTP fixture serves a malformed frame without involving a real daemon.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(data)) }))
		defer server.Close()
		client := server.Client()
		client.Transport = &testEngineTransport{base: server.URL, original: client.Transport}
		e := &engine{http: client}
		if _, err := e.logLines(context.Background(), uuid.NewString()); err == nil {
			t.Fatal("accepted malformed Docker output")
		}
	}
}

type testEngineTransport struct {
	base     string
	original http.RoundTripper
}

func (t *testEngineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	u, err := url.Parse(t.base + r.URL.Path)
	if err != nil {
		return nil, err
	}
	r.URL = u
	return t.original.RoundTrip(r)
}

func TestDockerOutputAcceptsLowerRestoredAttempt(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	ctx := context.Background()
	w := desired()
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	if err := d.Stop(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isStopped)
	w.Attempt = 9
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	if err := d.Stop(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isStopped)
	upperState, _, _ := d.read(w.ID)
	f.mu.Lock()
	f.containers[d.name(upperState)].output = []testOutputLine{{1, "2026-11-04T11:00:00Z", "bootstrap\n"}, {1, "2026-11-04T11:00:01Z", "upper admission\n"}}
	f.mu.Unlock()
	upper, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	w.Attempt = 2
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	st, _, _ := d.read(w.ID)
	f.mu.Lock()
	f.containers[d.name(st)].output = []testOutputLine{{1, "2026-11-04T12:00:00Z", "bootstrap\n"}, {1, "2026-11-04T12:00:01Z", "restored output\n"}}
	f.mu.Unlock()
	got, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, upper.Size, 1000)
	if err != nil || string(got.Data) != "restored output\n" {
		t.Fatalf("lower restored admission lost output: %+v %v", got, err)
	}
}

func TestShortCommittedSpoolIsNeverFilledWithZeros(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	ctx := context.Background()
	w := desired()
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	st, _, _ := d.read(w.ID)
	f.mu.Lock()
	f.containers[d.name(st)].output = []testOutputLine{{1, "2026-11-04T12:00:00Z", "bootstrap\n"}, {1, "2026-11-04T12:00:01Z", "committed data\n"}}
	f.mu.Unlock()
	if _, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 100); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(d.dir(w.ID), "logs", "stdout.log"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 100); err == nil {
		t.Fatal("fabricated a zero-filled committed prefix")
	}
}

func TestDockerGapIndexStaysBounded(t *testing.T) {
	state := outputState{First: map[domain.OutputStream]int64{}, Gaps: map[domain.OutputStream][]int64{}}
	for i := range 100000 {
		state.Gaps[domain.StreamStderr] = append(state.Gaps[domain.StreamStderr], int64(i))
		boundGaps(&state, domain.StreamStderr)
	}
	encoded, err := json.Marshal(state)
	if err != nil || len(encoded) > 1<<16 || state.First[domain.StreamStderr] == 0 || len(state.Gaps[domain.StreamStderr]) > 1024 {
		t.Fatalf("gap index exceeded durable read bound: %d %v", len(encoded), err)
	}
}

func TestDockerUnknownHistoryDoesNotLeakPartialCredentials(t *testing.T) {
	f := newFakeEngine(t)
	d := newTestDriver(t, f)
	ctx := context.Background()
	w := desired()
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, isReady)
	st, _, _ := d.read(w.ID)
	f.mu.Lock()
	f.containers[d.name(st)].output = []testOutputLine{{1, "2026-11-04T12:00:00Z", "credential-fragment"}}
	f.mu.Unlock()
	first, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 1000)
	if err != nil || len(first.Data) != 0 {
		t.Fatalf("initial partial line escaped: %+v %v", first, err)
	}
	f.mu.Lock()
	f.containers[d.name(st)].output = append(f.containers[d.name(st)].output, testOutputLine{1, "2026-11-04T12:00:01Z", "-tail\nsafe output\n"})
	f.mu.Unlock()
	got, err := d.ReadOutputWindow(ctx, w.ID, domain.StreamStdout, 0, 1000)
	if err != nil || string(got.Data) != "safe output\n" || !got.Discontinuity {
		t.Fatalf("continued credential fragment escaped: %+v %v", got, err)
	}
}
