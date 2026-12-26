package access

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Sessions end with their account (ADR-0030): a session remembers the account that opened it, and
// is checked again at least every recheckEvery, on requests and by Watch. When that account is
// disabled, or may no longer see the workload, or the store places the workload on another machine
// than the one it opened on (ADR-0035), or the session expires, the session ends and its upgraded
// connections (a notebook's kernel WebSockets) are closed.

// recheckEvery is how long a session's account is trusted before it's checked again.
const recheckEvery = 10 * time.Second

type session struct {
	workload uuid.UUID
	machine  uuid.UUID // where it ran when opened; another machine's server is another server
	tenant   uuid.UUID
	// user is the account that opened it, or uuid.Nil without one (dev, OIDC): nothing to recheck, so
	// a move to another machine doesn't end it either, but it reaches only the machine it opened on,
	// and only while that machine's agent is told to run the workload.
	user    uuid.UUID
	server  string // the SHA-256 of the token of the server it opened: a new attempt has a new one
	subject string
	ssh     bool                  // one SSH connection to a VM, with no cookie: its key opens nothing (ssh.go)
	expires time.Time             // zero for an SSH connection whose account can be checked: it lasts as long as that allows
	checked time.Time             // when its account was last found allowed; guarded by Server.mu
	conns   map[net.Conn]struct{} // upgraded connections; guarded by Server.mu
}

func (sess *session) expired(now time.Time) bool {
	return !sess.expires.IsZero() && !now.Before(sess.expires)
}

// session finds r's session for workload id, and its key: the first cookie, with the name for r's
// connection, that is one. Another may be there too, planted for this host by another under the same
// domain over plain HTTP (ADR-0036); it's another session, or none, so it can't stand for this one.
func (s *Server) session(r *http.Request, id uuid.UUID) (string, *session, bool) {
	name := s.cookieName(r)
	now := s.now().UTC()
	for _, c := range r.Cookies() {
		if c.Name != name || c.Value == "" {
			continue
		}
		key := credential.HashToken(c.Value)
		s.mu.Lock()
		sess, ok := s.sessions[key]
		s.mu.Unlock()
		if ok && !sess.ssh && sess.workload == id && !sess.expired(now) {
			return key, sess, true
		}
	}
	return "", nil, false
}

// end ends a session and closes its upgraded connections.
func (s *Server) end(key, why string) {
	s.mu.Lock()
	sess, ok := s.sessions[key]
	delete(s.sessions, key)
	var conns []net.Conn
	if ok {
		for c := range sess.conns {
			conns = append(conns, c)
		}
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	for _, c := range conns {
		_ = c.Close()
	}
	s.log.Info("workload access ended", "workload", sess.workload, "tenant", sess.tenant, "subject", sess.subject,
		"reason", why, "connections_closed", len(conns))
}

// check is what a session's account check depends on: many sessions can share one.
type check struct{ user, tenant, workload, machine uuid.UUID }

func (sess *session) check() check { return check{sess.user, sess.tenant, sess.workload, sess.machine} }

// endedWhy is why a check ends a session.
const endedWhy = "its account was disabled or may no longer see this workload, or it moved to another machine"

// allowedAll sets, for each check, whether its account may still see its workload, and the store
// still places the workload on the machine the session opened on, in one transaction. On an error,
// no answer is usable.
func (s *Server) allowedAll(ctx context.Context, checks map[check]bool) error {
	return s.store.InTx(ctx, func(q store.Queries) error {
		users := map[uuid.UUID]*domain.User{} // nil: no such account
		for c := range checks {
			u, seen := users[c.user]
			if !seen {
				got, err := q.UserByID(ctx, c.user)
				switch {
				case domain.IsNotFound(err):
				case err != nil:
					return err
				default:
					u = &got
				}
				users[c.user] = u
			}
			if u == nil {
				checks[c] = false
				continue
			}
			w, err := q.GetWorkload(ctx, c.tenant, c.workload)
			switch {
			case domain.IsNotFound(err):
				checks[c] = false
			case err != nil:
				return err
			default:
				checks[c] = u.MaySee(w) && w.MachineID == c.machine
			}
		}
		return nil
	})
}

// warnUnchecked logs a check that couldn't be made, unless the request that needed it went away.
func (s *Server) warnUnchecked(ctx context.Context, sess *session, err error) {
	if ctx.Err() == nil {
		s.log.Warn("couldn't check a workload session's account; it stays open until a check succeeds",
			"workload", sess.workload, "err", err)
	}
}

// stillAllowed checks sess's account if it's due, and ends the session if the account may no longer
// see its workload, or the workload moved to another machine. The request that finds it due claims the check, so concurrent ones don't repeat
// it. A store error lets this request through, and gives the check back to the next one.
func (s *Server) stillAllowed(ctx context.Context, key string, sess *session) bool {
	now := s.now().UTC()
	s.mu.Lock()
	due := sess.user != uuid.Nil && !now.Before(sess.checked.Add(recheckEvery))
	previous := sess.checked
	if due {
		sess.checked = now
	}
	s.mu.Unlock()
	if !due {
		return true
	}
	checks := map[check]bool{sess.check(): false}
	if err := s.allowedAll(ctx, checks); err != nil {
		s.mu.Lock()
		sess.checked = previous
		s.mu.Unlock()
		s.warnUnchecked(ctx, sess, err)
		return true
	}
	if !checks[sess.check()] {
		s.end(key, endedWhy)
		return false
	}
	return true
}

// Recheck checks every session at once: it ends expired ones, and those whose account may no longer
// see their workload or whose workload moved to another machine, closing their connections. Sessions that share an account and a workload are
// checked once, all in one transaction.
func (s *Server) Recheck(ctx context.Context) {
	now := s.now().UTC()
	s.mu.Lock()
	sessions := make(map[string]*session, len(s.sessions))
	for k, sess := range s.sessions {
		sessions[k] = sess
	}
	s.mu.Unlock()
	checks := map[check]bool{}
	for key, sess := range sessions {
		switch {
		case sess.expired(now):
			s.end(key, "it expired")
			delete(sessions, key)
		case sess.user != uuid.Nil:
			checks[sess.check()] = false
		}
	}
	if len(checks) == 0 {
		return
	}
	if err := s.allowedAll(ctx, checks); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("couldn't check workload sessions' accounts; they stay open until a check succeeds", "err", err)
		}
		return
	}
	for key, sess := range sessions {
		if sess.user == uuid.Nil {
			continue
		}
		if !checks[sess.check()] {
			s.end(key, endedWhy)
			continue
		}
		s.mu.Lock()
		sess.checked = now
		s.mu.Unlock()
	}
}

// Watch runs Recheck every recheckEvery until ctx ends.
func (s *Server) Watch(ctx context.Context) error {
	tick := time.NewTicker(recheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			s.Recheck(ctx)
		}
	}
}

// track keeps an upgraded connection with its session, so ending the session closes it. If the
// session has already ended, the connection is closed at once.
func (s *Server) track(key string, c net.Conn) net.Conn {
	s.mu.Lock()
	sess, ok := s.sessions[key]
	if !ok {
		s.mu.Unlock()
		_ = c.Close()
		return c
	}
	defer s.mu.Unlock()
	t := &trackedConn{Conn: c}
	t.forget = func() {
		s.mu.Lock()
		delete(sess.conns, t)
		s.mu.Unlock()
	}
	sess.conns[t] = struct{}{}
	return t
}

// trackedConn forgets itself when closed.
type trackedConn struct {
	net.Conn
	once   sync.Once
	forget func()
}

func (t *trackedConn) Close() error {
	t.once.Do(t.forget)
	return t.Conn.Close()
}

// hijackTracker gives the reverse proxy a ResponseWriter whose upgraded connection is tracked.
type hijackTracker struct {
	http.ResponseWriter
	track func(net.Conn) net.Conn
}

func (h hijackTracker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return h.track(c), rw, nil
}

func (h hijackTracker) Unwrap() http.ResponseWriter { return h.ResponseWriter }
