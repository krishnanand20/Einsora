// Package access is the access proxy (ADR-0017). It opens a workload's web server in the browser
// at the workload's own host: w-<id>.localhost on this machine, a different site from the dashboard
// and from every other workload, or w-<id>.<domain> for other computers (ADR-0036), a different
// origin, which is why it treats requests from the same site as foreign too. A one-time ticket from
// the API opens it; the proxy then keeps a session in a cookie for that host only, and adds the
// server's own token on the way in, so the token never reaches the browser.
package access

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Targets finds the Unix socket a running workload's server listens on, and its token: the agent
// backend.
type Targets interface {
	// Target is how to reach workload id on machine, where the store placed it: the token its server
	// expects, and a way to connect to it (its Unix socket, or its machine's relay; ADR-0035).
	Target(machine, id uuid.UUID) (token string, dial func(context.Context) (net.Conn, error), ok bool)
	// SSH is how to connect to VM id's sshd, on machine likewise (ADR-0046). A workload has one or the
	// other: never a web server for SSH, or an sshd for the web.
	SSH(machine, id uuid.UUID) (dial func(context.Context) (net.Conn, error), ok bool)
}

const (
	// cookieName is the session's cookie over plain HTTP, and secureCookieName over HTTPS: the
	// __Host- form, which a browser accepts only with Secure, Path=/, and no Domain, so a page on
	// another host of the same site (another workload) can't plant or replace it.
	cookieName       = "einsora_access"
	secureCookieName = "__Host-einsora_access"
	sessionTTL       = 12 * time.Hour
	openPath         = "/_einsora/open"
	maxSessions      = 10000
)

// hostsUnder is a workload's own host under domain: w-<workload ID>.<domain>, with any port.
func hostsUnder(domain string) *regexp.Regexp {
	return regexp.MustCompile(`^w-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.` +
		regexp.QuoteMeta(strings.ToLower(domain)) + `(:[0-9]{1,5})?$`)
}

type Server struct {
	store     store.Store
	targets   Targets
	log       *slog.Logger
	now       func() time.Time
	tokens    TokenResolver
	hosts     *regexp.Regexp // the hosts it answers (Serving)
	transport auth.Transport // what each request's connection can be trusted with (Serving)

	mu          sync.Mutex
	sessions    map[string]*session // by the SHA-256 of the cookie's value
	counting    sync.WaitGroup      // the writer of counts, while it runs (meter.go)
	counts      counts              // model requests and refusals not yet written (meter.go)
	countRetry  time.Duration       // how long before counts are tried again, more each time
	limits      limiter             // rate limits per endpoint key (limits.go)
	replicas    replicaHealth       // requests in flight to endpoints' replicas, and their failures (replicas.go)
	replayBytes atomic.Int64        // request bodies kept to send to another replica (replicas.go)
}

func New(st store.Store, targets Targets, log *slog.Logger, now func() time.Time) *Server {
	if now == nil {
		now = time.Now
	}
	return &Server{store: st, targets: targets, log: log, now: now, sessions: map[string]*session{}, countRetry: time.Second,
		hosts: hostsUnder("localhost")}
}

// Serving says how browsers reach the proxy (ADR-0036): it answers workloads' hosts under domain
// only (localhost until this is called), and t says what each request's connection can be trusted
// with, as for the API: tickets, sessions, and keys cross only HTTPS (directly, or through a proxy in
// EINSORA_TRUSTED_PROXIES), this machine, or plain HTTP the operator allowed.
func (s *Server) Serving(domain string, t auth.Transport) *Server {
	s.hosts, s.transport = hostsUnder(domain), t
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m := s.hosts.FindStringSubmatch(strings.ToLower(r.Host))
	if m == nil {
		http.NotFound(w, r) // only workload hosts: never a name an attacker's page could point here
		return
	}
	id := uuid.MustParse(m[1])
	if err := s.transport.CheckPrivate(r); err != nil {
		// At debug: the browser is told why, and anyone can send these, many of them.
		s.log.Debug("refused a request over a connection that isn't private", "workload", id, "peer", r.RemoteAddr, "err", err)
		const why = "Workloads open over HTTPS, from this machine, or over plain HTTP only if the operator allows it, and " +
			"never through a proxy that isn't in EINSORA_TRUSTED_PROXIES."
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || strings.HasPrefix(r.URL.Path, "/v1/") {
			endpointError(w, http.StatusForbidden, "forbidden", why, uuid.NewString())
		} else {
			page(w, http.StatusForbidden, why)
		}
		return
	}
	if r.URL.Path == openPath {
		s.open(w, r, id)
		return
	}
	if r.URL.Path == sshPath {
		s.ssh(w, r, id)
		return
	}
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || strings.HasPrefix(r.URL.Path, "/v1/") {
		s.endpoint(w, r, id)
		return
	}
	key, sess, ok := s.session(r, id)
	if !ok {
		page(w, http.StatusUnauthorized, "Open this workload from the Einsora dashboard.")
		return
	}
	if s.fromElsewhere(r) {
		page(w, http.StatusForbidden, "This request came from another site.")
		return
	}
	if !s.stillAllowed(r.Context(), key, sess) {
		page(w, http.StatusUnauthorized, "Your access to this workload has ended. Open it from the Einsora dashboard, if you still may.")
		return
	}
	token, dial, ok := s.targets.Target(sess.machine, id)
	switch {
	case !ok:
		page(w, http.StatusServiceUnavailable, "This workload isn't ready on its machine right now. Try again in a moment.")
		return
	case sess.server != credential.HashToken(token):
		// A session ends when its workload stops: the server that runs next is another one.
		s.end(key, "its workload restarted")
		page(w, http.StatusUnauthorized, "This workload has restarted since it was opened. Open it again from the Einsora dashboard.")
		return
	}
	s.proxy(dialing(dial), token).ServeHTTP(hijackTracker{ResponseWriter: w, track: func(c net.Conn) net.Conn { return s.track(key, c) }}, r)
}

// open takes a one-time ticket and starts a session for this workload's host. It answers with a
// page that moves on from this host, not a redirect: a SameSite=Strict cookie set during a
// navigation from another site (the dashboard) isn't sent until a navigation from this one.
func (s *Server) open(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now := s.now().UTC()
	t, opened, err := s.useTicket(r.Context(), r.URL.Query().Get("ticket"))
	machine := opened.MachineID
	switch {
	case domain.IsNotFound(err):
		page(w, http.StatusForbidden, "This link has been used or has expired. Open the workload again from the dashboard.")
		return
	case err != nil:
		s.log.Error("couldn't use an access ticket", "err", err)
		page(w, http.StatusInternalServerError, "Something went wrong opening this workload.")
		return
	case t.WorkloadID != id:
		page(w, http.StatusForbidden, "This link is for another workload.")
		return
	case opened.Kind == domain.KindVM:
		page(w, http.StatusForbidden, "This is a VM: connect to it with einsora ssh.")
		return
	}
	token, _, ok := s.targets.Target(machine, id)
	if !ok {
		page(w, http.StatusServiceUnavailable, "This workload isn't ready on its machine right now. Try again in a moment.")
		return
	}
	value, hash, err := credential.NewToken("")
	if err != nil {
		page(w, http.StatusInternalServerError, "Something went wrong opening this workload.")
		return
	}
	s.mu.Lock()
	var full []string
	if len(s.sessions) >= maxSessions {
		for k, sess := range s.sessions {
			if sess.expired(now) {
				full = append(full, k)
			}
		}
	}
	s.mu.Unlock()
	for _, k := range full {
		s.end(k, "it expired")
	}
	s.mu.Lock()
	for len(s.sessions) >= maxSessions { // still full: the oldest goes
		var oldest string
		for k, sess := range s.sessions { // SSH connections have their own limit, below this one
			if !sess.ssh && (oldest == "" || sess.expires.Before(s.sessions[oldest].expires)) {
				oldest = k
			}
		}
		s.mu.Unlock()
		s.end(oldest, "too many sessions are open")
		s.mu.Lock()
	}
	s.sessions[hash] = &session{workload: id, machine: machine, tenant: t.TenantID, user: t.UserID, server: credential.HashToken(token),
		subject: t.Subject, expires: now.Add(sessionTTL), checked: now, conns: map[net.Conn]struct{}{}}
	s.mu.Unlock()
	s.log.Info("workload opened", "workload", id, "tenant", t.TenantID, "subject", t.Subject)
	secure := s.transport.Secure(r)
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // HttpOnly and SameSite=Strict; Secure over HTTPS, and plain HTTP only where CheckPrivate allowed it
		Name: s.cookieName(r), Value: value, Path: "/", MaxAge: int(sessionTTL / time.Second),
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secure,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer") // the ticket is in this page's URL
	_, _ = fmt.Fprint(w, `<!doctype html><meta http-equiv="refresh" content="0; url=/"><title>Opening…</title><p>Opening…`)
}

// useTicket takes a one-time ticket, and returns it with the workload it opens, which is empty if it
// has been deleted since. A ticket whose account has been disabled, or may no longer see the workload,
// since it was given isn't found.
func (s *Server) useTicket(ctx context.Context, ticket string) (t domain.AccessTicket, w domain.Workload, err error) {
	err = s.store.InTx(ctx, func(q store.Queries) error {
		var err error
		if t, err = q.UseAccessTicket(ctx, credential.HashToken(ticket), s.now().UTC()); err != nil {
			return err
		}
		if w, err = q.GetWorkload(ctx, t.TenantID, t.WorkloadID); domain.IsNotFound(err) {
			w = domain.Workload{}
			return nil
		}
		if err != nil || t.UserID == uuid.Nil {
			return err
		}
		u, err := q.UserByID(ctx, t.UserID)
		if err == nil && !u.MaySee(w) {
			return domain.Errorf(domain.CodeNotFound, "the account that asked for this ticket may no longer see its workload")
		}
		return err
	})
	return t, w, err
}

// cookieName is the session cookie's name for r's connection: the __Host- form over HTTPS. Only that
// name counts there, so a cookie with the plain name, which another host of the site could set, is
// ignored.
func (s *Server) cookieName(r *http.Request) string {
	if s.transport.Secure(r) {
		return secureCookieName
	}
	return cookieName
}

// proxyCookie reports whether a cookie's name is one of the proxy's own, in any case: the workload
// never sees them, and can't set them.
func proxyCookie(name string) bool {
	return strings.EqualFold(name, cookieName) || strings.EqualFold(name, secureCookieName)
}

// fromElsewhere reports whether a browser says r comes from a page of another origin, and isn't a
// top-level navigation by GET or HEAD (a link the user followed). Same-site isn't enough: a page on
// another port of this workload's host (any program can listen on one), or at another workload's
// host under the same domain (ADR-0036), is same-site, and its requests carry the session. They must
// not reach the workload, which would take them as its own page's (its Origin is rewritten on the
// way in): not a script's request, not a form another page submits, and not a frame of its own
// around the workload, under the user's session.
func (s *Server) fromElsewhere(r *http.Request) bool {
	scheme := "http://"
	if s.transport.Secure(r) {
		scheme = "https://"
	}
	if o := r.Header.Get("Origin"); o != "" && !strings.EqualFold(o, scheme+r.Host) {
		return true
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-site", "cross-site":
		link := r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document" &&
			(r.Method == http.MethodGet || r.Method == http.MethodHead)
		return !link
	}
	return false
}

// dialing reaches a workload's server through dial: its Unix socket, or its machine's relay.
// Connections aren't reused, so one workload's can never carry another's requests.
func dialing(dial func(context.Context) (net.Conn, error)) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		DisableKeepAlives: true,
	}
}

// proxy forwards to the workload's server through transport (dialing), as if from localhost (the
// host its server expects), with its token, and without the proxy's cookie or any proxy's forwarding
// headers: the workload never sees the session that reaches it, or who and where the browser is.
func (s *Server) proxy(transport http.RoundTripper, token string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: "localhost"})
			pr.Out.Host = "localhost"
			pr.Out.Header.Set("Authorization", "token "+token)
			if pr.In.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", "http://localhost")
			}
			auth.DropForwarding(pr.Out.Header)
			var kept []string
			for _, c := range pr.In.Cookies() {
				if !proxyCookie(c.Name) {
					kept = append(kept, c.String())
				}
			}
			pr.Out.Header.Del("Cookie")
			if len(kept) > 0 {
				pr.Out.Header.Set("Cookie", strings.Join(kept, "; "))
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// The workload can't replace the proxy's cookie, or set cookies for other hosts: each is
			// parsed as a browser would, and kept host-only. One that doesn't parse is dropped.
			var kept []string
			for _, v := range resp.Header.Values("Set-Cookie") {
				c, err := http.ParseSetCookie(v)
				if err != nil || proxyCookie(c.Name) {
					continue
				}
				c.Domain = ""
				if v := c.String(); v != "" {
					kept = append(kept, v)
				}
			}
			resp.Header.Del("Set-Cookie")
			for _, v := range kept {
				resp.Header.Add("Set-Cookie", v)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, http.ErrAbortHandler) {
				s.log.Warn("couldn't reach a workload", "host", r.Host, "err", err)
			}
			page(w, http.StatusBadGateway, "This workload isn't answering right now.")
		},
	}
}

// page is a short message for the browser.
// retryUnavailable is Retry-After, in seconds, on every 503: a workload's machine may be
// reconnecting its relay.
const retryUnavailable = "5"

func page(w http.ResponseWriter, code int, msg string) {
	if code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", retryUnavailable)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, "<!doctype html><title>Einsora</title><p>%s", html.EscapeString(msg))
}
