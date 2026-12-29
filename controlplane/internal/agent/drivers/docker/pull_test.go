package docker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// pullingEngine is a Docker that has no image yet and answers a pull with what answer writes.
func pullingEngine(t *testing.T, answer func(io.Writer)) *engine {
	t.Helper()
	pulled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/images/create":
			answer(w)
			pulled = true
		case pulled:
			_, _ = io.WriteString(w, `{"Id":"sha256:abc"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return &engine{http: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}}}
}

// How far a pull has come only grows: by each byte downloaded and unpacked, and each layer done. Neither
// a layer that starts over, nor one that's waiting or retried, nor seconds spent unpacking count
// (ADR-0049). The messages are as Docker 29 sends them.
func TestPullProgress(t *testing.T) {
	messages := []struct {
		message string
		want    int64 // the total so far
	}{
		{`{"status":"Pulling from vllm/vllm-openai","id":"v0.11.0"}`, 0},
		{`{"status":"Pulling fs layer","progressDetail":{},"id":"aaa"}`, 0},
		{`{"status":"Already exists","progressDetail":{},"id":"bbb"}`, 1},
		{`{"status":"Downloading","progressDetail":{"current":100,"total":900},"progress":"[=>  ]","id":"aaa"}`, 101},
		{`{"status":"Downloading","progressDetail":{"current":300,"total":900},"id":"aaa"}`, 301},
		{`{"status":"Retrying in 5 seconds","progressDetail":{},"id":"aaa"}`, 301},
		{`{"status":"Retrying in 4 seconds","progressDetail":{},"id":"aaa"}`, 301},
		{`{"status":"Downloading","progressDetail":{"current":50,"total":900},"id":"aaa"}`, 301},
		{`{"status":"Downloading","progressDetail":{"current":900,"total":900},"id":"aaa"}`, 901},
		{`{"status":"Verifying Checksum","progressDetail":{},"id":"aaa"}`, 901},
		{`{"status":"Download complete","progressDetail":{"hidecounts":true},"id":"aaa"}`, 902},
		{`{"status":"Extracting","progressDetail":{"current":1,"units":"s"},"id":"aaa"}`, 902},
		{`{"status":"Extracting","progressDetail":{"current":2,"units":"s"},"id":"aaa"}`, 902},
		{`{"status":"Extracting","progressDetail":{"current":700,"total":900},"id":"aaa"}`, 1602},
		{`{"status":"Pull complete","progressDetail":{},"id":"aaa"}`, 1603},
		{`{"status":"Pull complete","progressDetail":{},"id":"aaa"}`, 1603},
		{`{"status":"Digest: sha256:0123"}`, 1603},
	}
	var want, got []int64
	total := int64(0)
	for _, m := range messages {
		if m.want != total {
			total = m.want
			want = append(want, total)
		}
	}
	e := pullingEngine(t, func(w io.Writer) {
		for _, m := range messages {
			_, _ = io.WriteString(w, m.message+"\r\n")
		}
	})
	id, err := e.ensureImage(context.Background(), "repo:tag", func(n int64) { got = append(got, n) })
	if err != nil || id != "sha256:abc" {
		t.Fatalf("ensureImage = %q, %v", id, err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("progress = %v, want %v", got, want)
	}
}

// A slow pull of a large image answers with far more than one message may hold: a line for every bit
// downloaded, for hours. Only a single message that's too long is refused, and an error ends it.
func TestALongPullIsReadToItsEnd(t *testing.T) {
	none := func(int64) {}
	t.Run("long", func(t *testing.T) {
		const messages = 200_000 // 21 MB
		var last int64
		e := pullingEngine(t, func(w io.Writer) {
			for i := range messages {
				_, _ = fmt.Fprintf(w, `{"status":"Downloading","progressDetail":{"current":%d,"total":13000000000},"progress":"[=>      ]","id":"abcdef012345"}`+"\r\n", i+1)
			}
		})
		if _, err := e.ensureImage(context.Background(), "repo:tag", func(n int64) { last = n }); err != nil || last != messages {
			t.Errorf("a long pull: %v, at %d of %d", err, last, messages)
		}
	})
	t.Run("one message too long", func(t *testing.T) {
		e := pullingEngine(t, func(w io.Writer) {
			_, _ = io.WriteString(w, `{"status":"`+strings.Repeat("x", 3*maxPullMessage)+`"}`)
		})
		if _, err := e.ensureImage(context.Background(), "repo:tag", none); err == nil {
			t.Error("a message over the limit was read")
		}
	})
	t.Run("error", func(t *testing.T) {
		e := pullingEngine(t, func(w io.Writer) {
			_, _ = io.WriteString(w, `{"status":"Downloading","progressDetail":{"current":1},"id":"a"}`+"\r\n"+`{"error":"unexpected EOF","errorDetail":{"message":"unexpected EOF"}}`+"\r\n")
		})
		if _, err := e.ensureImage(context.Background(), "repo:tag", none); err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
			t.Errorf("a pull that failed: %v", err)
		}
	})
	t.Run("layers made up", func(t *testing.T) {
		var so pullProgress
		for i := range 3 * maxPullParts {
			so.add(pullMessage{ID: fmt.Sprint(i), Status: "Pull complete"})
		}
		if len(so.parts) != maxPullParts || so.total != maxPullParts {
			t.Errorf("%d parts kept, %d counted; want %d", len(so.parts), so.total, maxPullParts)
		}
	})
}

// What a pull has so far is in the workload's status while it goes on.
func TestAPullsProgressIsReported(t *testing.T) {
	f := newFakeEngine(t)
	blocked := make(chan struct{})
	f.haveImage, f.pullBlock = false, blocked
	f.pullAnswer = `{"status":"Downloading","progressDetail":{"current":4096},"id":"a"}` + "\r\n"
	d := newTestDriver(t, f)
	w := desired()
	if err := d.Run(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	awaitStatus(t, d, w.ID, func(st protocol.Status) bool {
		return st.State == protocol.StateProgressing && st.Code == protocol.CodePullingImage && st.Progress == 4096
	})
	close(blocked)
	awaitStatus(t, d, w.ID, func(st protocol.Status) bool { return st.State == protocol.StateReady && st.Progress == 0 })
}
