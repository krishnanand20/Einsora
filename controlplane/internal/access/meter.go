package access

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Request and token counts (ADR-0033): the gateway counts every model request it forwards, per
// endpoint, credential, and UTC hour. Tokens are what the model server reported: a JSON response's
// usage, or a stream's final usage chunk; a successful response without one is counted as unreported,
// never guessed. Counting reads a copy of what passes through, and writes in the background (count),
// so the response is never held back or changed.

const (
	// maxMetered bounds what's kept to find a JSON response's usage, or one line of a stream: a usage
	// object is small, and a longer response is counted as unreported.
	maxMetered = 256 << 10
	// maxTokens is the most tokens one request may report, in either count: a bigger number isn't a
	// real count, and summing it could overflow the team's report.
	maxTokens = 1 << 24
	// countTimeout bounds one write of counts.
	countTimeout = 5 * time.Second
	// countAttempts is how many times counts are tried before they're logged and dropped.
	countAttempts = 3
)

type tokenUsage struct {
	PromptTokens     int64
	CompletionTokens int64
}

// usageIn reads the usage of an OpenAI-style response or stream chunk: nil unless it reports both
// counts, each between 0 and maxTokens.
func usageIn(b []byte) *tokenUsage {
	var v struct {
		Usage *struct {
			PromptTokens     *int64 `json:"prompt_tokens"`
			CompletionTokens *int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if !bytes.Contains(b, []byte(`"usage"`)) || json.Unmarshal(b, &v) != nil || v.Usage == nil {
		return nil
	}
	p, c := v.Usage.PromptTokens, v.Usage.CompletionTokens
	if p == nil || c == nil || *p < 0 || *c < 0 || *p > maxTokens || *c > maxTokens {
		return nil
	}
	return &tokenUsage{PromptTokens: *p, CompletionTokens: *c}
}

// ending is how a response's body ended.
type ending int

const (
	endedWhole  ending = iota // read to its end
	endedBroken               // reading it from the model server failed
	endedEarly                // closed before its end: the client went away
)

// meteredBody passes a response through, watching for its usage, and calls done once when it's
// closed, which the reverse proxy does after copying it.
type meteredBody struct {
	io.ReadCloser
	stream bool
	buf    bytes.Buffer // a JSON response, or a stream's unfinished line
	over   bool         // the JSON response, or the current line, is longer than maxMetered
	usage  *tokenUsage
	whole  bool
	broken bool
	once   sync.Once
	done   func(*tokenUsage, ending)
}

func meter(resp *http.Response, done func(*tokenUsage, ending)) {
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	resp.Body = &meteredBody{ReadCloser: resp.Body, stream: media == "text/event-stream", done: done}
}

func (m *meteredBody) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	m.observe(p[:n])
	switch {
	case err == io.EOF:
		m.whole = true
	case err != nil:
		m.broken = true
	}
	return n, err
}

func (m *meteredBody) Close() error {
	err := m.ReadCloser.Close()
	m.finish()
	return err
}

func (m *meteredBody) observe(b []byte) {
	if !m.stream {
		if !m.over {
			if m.buf.Len()+len(b) > maxMetered {
				m.over = true
				m.buf.Reset()
				return
			}
			m.buf.Write(b)
		}
		return
	}
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if !m.over && m.buf.Len()+len(b) <= maxMetered {
				m.buf.Write(b)
			} else {
				m.over = true
				m.buf.Reset()
			}
			return
		}
		if !m.over && m.buf.Len()+i <= maxMetered {
			m.buf.Write(b[:i])
			m.line()
		}
		m.buf.Reset()
		m.over = false
		b = b[i+1:]
	}
}

// line reads one complete stream line in buf: a data line with a usage keeps it.
func (m *meteredBody) line() {
	if data, ok := bytes.CutPrefix(bytes.TrimSpace(m.buf.Bytes()), []byte("data:")); ok {
		if u := usageIn(bytes.TrimSpace(data)); u != nil {
			m.usage = u
		}
	}
}

func (m *meteredBody) finish() {
	m.once.Do(func() {
		switch {
		case m.over:
		case m.stream:
			m.line() // a last line without a newline
		default:
			m.usage = usageIn(m.buf.Bytes())
		}
		m.buf.Reset()
		how := endedEarly
		switch {
		case m.broken:
			how = endedBroken
		case m.whole:
			how = endedWhole
		}
		m.done(m.usage, how)
	})
}

// recordInference counts one request: an error if the model server answered 4xx or 5xx, or broke off
// its answer; its tokens if it reported them; otherwise unreported. It's written in the background
// (count), so it never holds up the response.
func (s *Server) recordInference(p domain.Principal, w domain.Workload, status int, usage *tokenUsage, how ending) {
	u := domain.InferenceUsage{TenantID: w.TenantID, WorkloadID: w.ID, PeriodStart: s.now().UTC().Truncate(time.Hour),
		Via: p.Via, CredentialID: p.UserID, UserID: p.UserID, Requests: 1}
	if p.Via == domain.AuthEndpointKey {
		u.CredentialID = p.KeyID
	}
	switch {
	case status >= 400 || how == endedBroken:
		u.Errors = 1
	case usage == nil:
		u.Unreported = 1
	default:
		u.PromptTokens, u.CompletionTokens = usage.PromptTokens, usage.CompletionTokens
	}
	s.count(u)
}

// counts adds up model requests (ADR-0033) and requests refused for a key's rate limit (ADR-0034)
// until they're written. Requests can end far faster than a transaction each could be written, so one
// writer writes them, each write one transaction with everything counted since the one before (a
// group commit): when the gateway is quiet, each request is written as it ends; under load, a write
// takes many. Rows are added up by what a report row is: endpoint, how it was called, credential,
// and hour.
type counts struct {
	mu      sync.Mutex
	pending map[countKey]domain.InferenceUsage
	writing bool
}

type countKey struct {
	workload, credential uuid.UUID
	via                  domain.AuthMethod
	hour                 time.Time
}

// count adds u to what's waiting to be written, and starts the writer unless it's running.
func (s *Server) count(u domain.InferenceUsage) {
	s.counts.mu.Lock()
	defer s.counts.mu.Unlock()
	s.counts.add(u)
	if !s.counts.writing {
		s.counts.writing = true
		s.counting.Add(1)
		go s.writeCounts()
	}
}

// add adds u to what's pending; the caller holds mu.
func (c *counts) add(u domain.InferenceUsage) {
	if c.pending == nil {
		c.pending = map[countKey]domain.InferenceUsage{}
	}
	k := countKey{workload: u.WorkloadID, credential: u.CredentialID, via: u.Via, hour: u.PeriodStart}
	if sum, ok := c.pending[k]; ok {
		sum.Requests += u.Requests
		sum.Errors += u.Errors
		sum.PromptTokens += u.PromptTokens
		sum.CompletionTokens += u.CompletionTokens
		sum.Unreported += u.Unreported
		sum.Limited += u.Limited
		u = sum
	}
	c.pending[k] = u
}

// writeCounts writes what's waiting, one transaction at a time, until nothing is. A write that fails
// is tried again with whatever was counted meanwhile, a little later each time; the last of
// countAttempts tries writes each count in its own transaction, so one that can't be written keeps out
// none of the others. What still fails is logged, each with how many requests, and dropped, so a
// database that's gone doesn't hold up shutdown (about 18 seconds at most). A count for an endpoint
// that's gone is logged and skipped, without the rest.
func (s *Server) writeCounts() {
	defer s.counting.Done()
	failed := 0
	for {
		s.counts.mu.Lock()
		batch := s.counts.pending
		if len(batch) == 0 {
			s.counts.writing = false
			s.counts.mu.Unlock()
			return
		}
		s.counts.pending = nil
		s.counts.mu.Unlock()
		if failed+1 == countAttempts {
			failed = 0
			s.writeEachCount(batch)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), countTimeout)
		var gone []domain.InferenceUsage
		err := s.store.InTx(ctx, func(q store.Queries) error {
			gone = gone[:0]
			for _, u := range batch {
				switch err := q.AddInferenceUsage(ctx, u); {
				case domain.IsNotFound(err):
					gone = append(gone, u)
				case err != nil:
					return err
				}
			}
			return nil
		})
		cancel()
		if err == nil {
			failed = 0
			for _, u := range gone {
				s.log.Warn("model requests not counted: their endpoint is gone", countAttrs(u)...)
			}
			continue
		}
		failed++
		s.log.Warn("couldn't count model requests; trying again", "attempt", failed, "err", err)
		s.counts.mu.Lock()
		for _, u := range batch {
			s.counts.add(u)
		}
		s.counts.mu.Unlock()
		time.Sleep(time.Duration(failed) * s.countRetry)
	}
}

// writeEachCount writes each count in its own transaction, all within countTimeout, and logs those
// that fail: the last try, so a count that can't be written costs only itself.
func (s *Server) writeEachCount(batch map[countKey]domain.InferenceUsage) {
	ctx, cancel := context.WithTimeout(context.Background(), countTimeout)
	defer cancel()
	for _, u := range batch {
		err := s.store.InTx(ctx, func(q store.Queries) error { return q.AddInferenceUsage(ctx, u) })
		switch {
		case domain.IsNotFound(err):
			s.log.Warn("model requests not counted: their endpoint is gone", countAttrs(u)...)
		case err != nil:
			s.log.Error("model requests not counted", append(countAttrs(u), "err", err)...)
		}
	}
}

func countAttrs(u domain.InferenceUsage) []any {
	return []any{"tenant", u.TenantID, "workload", u.WorkloadID, "via", u.Via, "credential", u.CredentialID, "hour", u.PeriodStart,
		"requests", u.Requests, "errors", u.Errors, "limited", u.Limited}
}

// WaitForCounts waits until every model request already answered has been counted: at shutdown, after
// the server stops taking requests.
func (s *Server) WaitForCounts() { s.counting.Wait() }
