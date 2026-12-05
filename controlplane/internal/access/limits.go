package access

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Rate limits per endpoint key (ADR-0034): a key with a limit of N requests a minute has a bucket
// that holds up to N requests and refills at N a minute, so an app may send a burst of N, then N a
// minute. A request over the limit isn't forwarded: it gets 429 with Retry-After and OpenAI's
// x-ratelimit headers, which OpenAI-style clients understand, and is counted as limited. Buckets live
// in this gateway's memory: a restart fills them again, and another gateway would keep its own. API
// tokens have no limit.

// bucket is one key's limit: tokens are the requests it may send now.
type bucket struct {
	rpm    int
	tokens float64
	at     time.Time // when tokens was last brought up to date
}

// limiter holds the buckets of keys used in the last minute: a bucket idle for a minute is full
// again, the same as none, so it's dropped.
type limiter struct {
	mu      sync.Mutex
	buckets map[uuid.UUID]*bucket
	swept   time.Time
}

// rate is what a request learns about its key's limit.
type rate struct {
	limit     int           // requests a minute; 0 for none
	allowed   bool          // the request may go
	remaining int           // requests the key may send now, after this one
	retry     time.Duration // until one more may go, when refused
	reset     time.Duration // until the bucket is full again
}

// take takes one request from key's bucket, limited to rpm a minute (0: none), at time now.
func (l *limiter) take(key uuid.UUID, rpm int, now time.Time) rate {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[uuid.UUID]*bucket{}
	}
	if now.Sub(l.swept) >= time.Minute {
		for id, b := range l.buckets {
			if now.Sub(b.at) >= time.Minute {
				delete(l.buckets, id)
			}
		}
		l.swept = now
	}
	if rpm <= 0 {
		delete(l.buckets, key)
		return rate{allowed: true}
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{rpm: rpm, tokens: float64(rpm), at: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.at); elapsed > 0 {
		b.tokens += elapsed.Minutes() * float64(b.rpm)
		b.at = now
	}
	b.rpm = rpm // a changed limit applies from now on
	b.tokens = min(b.tokens, float64(rpm))
	r := rate{limit: rpm}
	perSecond := float64(rpm) / 60
	if b.tokens >= 1 {
		b.tokens--
		r.allowed = true
	} else {
		r.retry = upToMillisecond((1 - b.tokens) / perSecond)
	}
	r.remaining = int(b.tokens)
	r.reset = upToMillisecond((float64(rpm) - b.tokens) / perSecond)
	return r
}

func upToMillisecond(seconds float64) time.Duration {
	return time.Duration(math.Ceil(seconds*1000)) * time.Millisecond
}

// rateHeaders are OpenAI's rate-limit headers. A response carries them only from the gateway: the
// model server's own are removed.
var rateHeaders = []string{"X-Ratelimit-Limit-Requests", "X-Ratelimit-Remaining-Requests", "X-Ratelimit-Reset-Requests"}

// setHeaders adds OpenAI's rate-limit headers: the limit, what's left, and when it's whole again.
func (r rate) setHeaders(h http.Header) {
	h.Set("X-Ratelimit-Limit-Requests", strconv.Itoa(r.limit))
	h.Set("X-Ratelimit-Remaining-Requests", strconv.Itoa(r.remaining))
	h.Set("X-Ratelimit-Reset-Requests", r.reset.String())
}

// refuse answers a request over its key's limit: 429, with when to try again in whole seconds
// (Retry-After) and in milliseconds (retry-after-ms, which the OpenAI SDKs read first).
func (r rate) refuse(w http.ResponseWriter, requestID string) {
	r.setHeaders(w.Header())
	seconds := max(1, int(math.Ceil(r.retry.Seconds())))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.Header().Set("Retry-After-Ms", strconv.FormatInt(r.retry.Milliseconds(), 10))
	endpointError(w, http.StatusTooManyRequests, "rate_limit_exceeded",
		fmt.Sprintf("this endpoint key is limited to %d requests a minute: try again in %d second(s)", r.limit, seconds), requestID)
}

// refusals adds up requests refused for their key's limit until they're written. They can come far
// faster than requests a model answers, so one writer writes them, each write one transaction with
// every refusal since the one before, within countTimeout: one write at a time, however many arrive.
type refusals struct {
	mu      sync.Mutex
	pending map[refusalKey]domain.InferenceUsage
	writing bool
}

type refusalKey struct {
	workload, key uuid.UUID
	hour          time.Time
}

// recordLimited counts one request refused for its key's limit (Limited, not Requests: it never
// reached the model server).
func (s *Server) recordLimited(p domain.Principal, w domain.Workload) {
	k := refusalKey{workload: w.ID, key: p.KeyID, hour: s.now().UTC().Truncate(time.Hour)}
	s.refused.mu.Lock()
	defer s.refused.mu.Unlock()
	if s.refused.pending == nil {
		s.refused.pending = map[refusalKey]domain.InferenceUsage{}
	}
	u, ok := s.refused.pending[k]
	if !ok {
		u = domain.InferenceUsage{TenantID: w.TenantID, WorkloadID: w.ID, PeriodStart: k.hour, Via: domain.AuthEndpointKey,
			CredentialID: p.KeyID, UserID: p.UserID}
	}
	u.Limited++
	s.refused.pending[k] = u
	if !s.refused.writing {
		s.refused.writing = true
		s.counting.Add(1)
		go s.writeRefusals()
	}
}

func (s *Server) writeRefusals() {
	defer s.counting.Done()
	for {
		s.refused.mu.Lock()
		batch := s.refused.pending
		if len(batch) == 0 {
			s.refused.writing = false
			s.refused.mu.Unlock()
			return
		}
		s.refused.pending = nil
		s.refused.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), countTimeout)
		err := s.store.InTx(ctx, func(q store.Queries) error {
			for _, u := range batch {
				if err := q.AddInferenceUsage(ctx, u); err != nil {
					return err
				}
			}
			return nil
		})
		cancel()
		if err != nil {
			for _, u := range batch {
				s.log.Error("requests over a key's rate limit not counted", "workload", u.WorkloadID, "key", u.CredentialID,
					"count", u.Limited, "err", err)
			}
		}
	}
}
