package access

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/redact"
)

// Failover between an endpoint's replicas (ADR-0038). A request goes to one of the endpoint's running
// replicas, and to the next if that one can't be reached or answers that it can't take it, before
// anything has reached the client: two servers' answers are never spliced.

const (
	// maxReplayed is the largest request body kept to send again to another replica; a larger one
	// goes to one replica only.
	maxReplayed = 4 << 20
	// maxReplayedAtOnce bounds the bodies kept across all requests at once, so many slow or large
	// requests can't take the host's memory; past it, a request goes to one replica only.
	maxReplayedAtOnce = 64 << 20
	// breakerFailures in a row skip a replica for breakerPause, after which it's tried again.
	breakerFailures = 3
	breakerPause    = 30 * time.Second
	// maxFailing bounds the replicas whose failures are remembered at once.
	maxFailing = 10000
)

// replicaHealth is what the gateway remembers about replicas between requests: the requests in flight
// to each, and failures in a row, which skip a replica for a while (a circuit breaker). It's only in
// memory: after a restart, every replica starts healthy.
type replicaHealth struct {
	mu       sync.Mutex
	inFlight map[uuid.UUID]int
	failing  map[uuid.UUID]failures
	turn     int // rotates replicas that are otherwise equal, so idle ones share requests
}

type failures struct {
	inARow int
	until  time.Time // skipped until then, once inARow reaches breakerFailures
}

// order is the replicas a request tries, in turn: those on the class the endpoint asked for, fewest
// requests in flight first; then those on a fallback, in the order of the endpoint's fallback list,
// since CPU inference, say, is much slower. Replicas being skipped are left out, unless every one is:
// a request that might succeed isn't refused.
func (h *replicaHealth) order(endpoint domain.Workload, running []domain.Workload, now time.Time) []domain.Workload {
	h.mu.Lock()
	defer h.mu.Unlock()
	try := make([]domain.Workload, 0, len(running))
	for _, w := range running {
		if f, ok := h.failing[w.ID]; !ok || !now.Before(f.until) {
			try = append(try, w)
		}
	}
	if len(try) == 0 {
		try = append(try, running...)
	}
	h.turn = (h.turn + 1) % len(try)
	try = slices.Concat(try[h.turn:], try[:h.turn])
	rank := func(w domain.Workload) int {
		if w.PlacedClass == endpoint.GPUClass {
			return 0
		}
		if i := slices.Index(endpoint.Fallback, w.PlacedClass); i >= 0 {
			return 1 + i
		}
		return 1 + len(endpoint.Fallback)
	}
	slices.SortStableFunc(try, func(a, b domain.Workload) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(h.inFlight[a.ID], h.inFlight[b.ID]))
	})
	return try
}

func (h *replicaHealth) start(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.inFlight == nil {
		h.inFlight = map[uuid.UUID]int{}
	}
	h.inFlight[id]++
}

func (h *replicaHealth) end(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.inFlight[id]--; h.inFlight[id] <= 0 {
		delete(h.inFlight, id)
	}
}

// failed counts a failure of replica id: the breakerFailures-th in a row, or any after it, skips it
// for breakerPause.
func (h *replicaHealth) failed(id uuid.UUID, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failing == nil {
		h.failing = map[uuid.UUID]failures{}
	}
	f, ok := h.failing[id]
	if !ok && len(h.failing) >= maxFailing {
		for k, v := range h.failing {
			if !now.Before(v.until) {
				delete(h.failing, k)
			}
		}
		if len(h.failing) >= maxFailing {
			return // not remembered, so never skipped: the safe side
		}
	}
	if f.inARow++; f.inARow >= breakerFailures {
		f.until = now.Add(breakerPause)
	}
	h.failing[id] = f
}

// answered forgets replica id's failures.
func (h *replicaHealth) answered(id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.failing, id)
}

// reserveReplay sets aside n bytes of maxReplayedAtOnce for a body to keep, if there's room.
func (s *Server) reserveReplay(n int64) bool {
	if s.replayBytes.Add(n) > maxReplayedAtOnce {
		s.replayBytes.Add(-n)
		return false
	}
	return true
}

// failsOver is whether a replica's answer sends the request to the next: it can't take the request
// now, so another might.
func failsOver(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// errNoReplica is what a request gets when no replica could be reached.
var errNoReplica = errors.New("no replica could be reached")

// failover sends one request to an endpoint's replicas in turn, until one answers.
type failover struct {
	s         *Server
	p         domain.Principal
	requestID string
	endpoint  domain.Workload
	replicas  []domain.Workload // in the order to try
	body      []byte            // the request's body, sent again to each replica tried
	replay    bool              // body is the whole body; otherwise the request goes to one replica only
	served    domain.Workload   // the replica whose answer the client gets
	holding   uuid.UUID         // the replica counted in flight until the client's answer is sent
}

func (f *failover) RoundTrip(out *http.Request) (*http.Response, error) {
	tries := f.replicas
	if !f.replay {
		tries = tries[:1]
	}
	err := errNoReplica
	for i, rep := range tries {
		last := i == len(tries)-1
		token, dial, ok := f.s.targets.Target(rep.MachineID, rep.ID)
		if !ok {
			f.s.replicas.failed(rep.ID, f.s.now())
			f.next(rep, "it isn't ready on its machine", last)
			continue
		}
		req := out.Clone(out.Context())
		req.Header.Set("Authorization", "Bearer "+token)
		if f.replay {
			req.Body, req.ContentLength, req.TransferEncoding = nil, int64(len(f.body)), nil
			if len(f.body) > 0 {
				req.Body = io.NopCloser(bytes.NewReader(f.body))
			}
		}
		f.s.replicas.start(rep.ID)
		resp, rtErr := dialing(dial).RoundTrip(req)
		switch {
		case rtErr != nil && out.Context().Err() != nil:
			// The client went away: no replica's failure.
			f.s.replicas.end(rep.ID)
			return nil, rtErr
		case rtErr != nil:
			f.s.replicas.end(rep.ID)
			f.s.replicas.failed(rep.ID, f.s.now())
			f.next(rep, "it couldn't be reached: "+redact.Secrets(rtErr.Error()), last)
			err = rtErr
			continue
		case failsOver(resp.StatusCode) && !last:
			f.s.replicas.end(rep.ID)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusTooManyRequests { // busy isn't broken
				f.s.replicas.failed(rep.ID, f.s.now())
			}
			f.next(rep, "it answered "+strconv.Itoa(resp.StatusCode), false)
			continue
		}
		if failsOver(resp.StatusCode) && resp.StatusCode != http.StatusTooManyRequests {
			f.s.replicas.failed(rep.ID, f.s.now())
		} else {
			f.s.replicas.answered(rep.ID)
		}
		f.served, f.holding = rep, rep.ID
		return resp, nil
	}
	return nil, err
}

// next logs that a request is leaving replica rep: in the operator's log, with the request ID, not
// in the timeline, which would grow by a line per request.
func (f *failover) next(rep domain.Workload, why string, last bool) {
	if last {
		return // ErrorHandler logs it
	}
	f.s.log.Warn("endpoint request failed over to another replica", "request_id", f.requestID, "tenant", f.p.TenantSlug,
		"workload", f.endpoint.ID, "replica", rep.Replica, "why", why)
}

// release ends the in-flight count of the replica that answered, once its answer has been sent.
func (f *failover) release() {
	if f.holding != uuid.Nil {
		f.s.replicas.end(f.holding)
		f.holding = uuid.Nil
	}
}
