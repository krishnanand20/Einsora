package access_test

import (
	"crypto/tls"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
)

// The proxy as other computers reach it (ADR-0036): workloads at w-<id>.ws.example.test.
const wsDomain = "ws.example.test"

// call is one request to the proxy: from remote (fromThisMachine if empty), over TLS if tls is set.
type call struct {
	method, host, path, remote string
	tls                        bool
	header                     map[string]string
	cookies                    []*http.Cookie
}

func (c call) to(h http.Handler) *httptest.ResponseRecorder {
	if c.method == "" {
		c.method = "GET"
	}
	scheme := "http://"
	if c.tls {
		scheme = "https://"
	}
	r := httptest.NewRequest(c.method, scheme+c.host+c.path, nil)
	r.RemoteAddr = fromThisMachine
	if c.remote != "" {
		r.RemoteAddr = c.remote
	}
	if !c.tls {
		r.TLS = nil
	} else if r.TLS == nil {
		r.TLS = &tls.ConnectionState{}
	}
	for k, v := range c.header {
		r.Header.Set(k, v)
	}
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// serving is the fixture's proxy, serving workloads under wsDomain with transport t.
func serving(t *testing.T, tr auth.Transport) (fixture, *access.Server) {
	t.Helper()
	f := newFixture(t)
	srv := access.New(f.st, f.targets, slog.New(slog.DiscardHandler), nil).Serving(wsDomain, tr)
	f.proxy = srv
	return f, srv
}

func (f fixture) under(host string) string { return "w-" + f.workload.String() + "." + host }

var proxyOnThisMachine = auth.Transport{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}

// viaProxy is what a TLS proxy on this machine adds to a browser's request.
func viaProxy(more map[string]string) map[string]string {
	h := map[string]string{"X-Forwarded-For": "198.51.100.7", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "evil.example",
		"Forwarded": "for=198.51.100.7;proto=https", "Via": "1.1 caddy", "X-Real-Ip": "198.51.100.7"}
	for k, v := range more {
		h[k] = v
	}
	return h
}

// Under a domain, the proxy answers its workloads' hosts there only, in any case and on any port:
// not *.localhost, and not a name that merely contains the domain.
func TestServingUnderADomain(t *testing.T) {
	f, _ := serving(t, proxyOnThisMachine)
	for host, want := range map[string]int{
		f.under(wsDomain):                      http.StatusUnauthorized, // a workload's host: no session yet
		strings.ToUpper(f.under(wsDomain)):     http.StatusUnauthorized,
		f.under(wsDomain) + ":8443":            http.StatusUnauthorized,
		f.under("localhost:8090"):              http.StatusNotFound,
		f.under(wsDomain + ".evil.example"):    http.StatusNotFound,
		f.under("x" + wsDomain):                http.StatusNotFound,
		f.under("a." + wsDomain):               http.StatusNotFound,
		wsDomain:                               http.StatusNotFound,
		"w-not-a-uuid." + wsDomain:             http.StatusNotFound,
		"evil.example/" + f.under(wsDomain):    http.StatusNotFound,
		f.under(wsDomain) + ".":                http.StatusNotFound,
		"w-" + f.workload.String() + wsDomain:  http.StatusNotFound,
		"ww-" + f.workload.String() + wsDomain: http.StatusNotFound,
	} {
		u, err := url.Parse("http://" + host)
		if err != nil {
			continue // not a host a request could name
		}
		if rec := (call{host: u.Host, path: "/lab"}).to(f.proxy); rec.Code != want {
			t.Errorf("%s: %d; want %d", host, rec.Code, want)
		}
	}
}

// Over HTTPS, through a trusted proxy or directly, the session is a Secure __Host- cookie, which
// another workload's page under the domain can't plant or replace; only that name counts, and only
// a page of the workload's own https:// origin may use it. The workload sees none of what the proxy
// in front added: not the browser's address, and not that proxy's idea of the URL.
func TestOverHTTPS(t *testing.T) {
	for name, via := range map[string]struct {
		tls    bool
		header func(map[string]string) map[string]string
	}{
		"through a trusted proxy": {false, viaProxy},
		"directly":                {true, func(h map[string]string) map[string]string { return h }},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := serving(t, proxyOnThisMachine)
			host := f.under(wsDomain)
			req := func(c call) *httptest.ResponseRecorder {
				c.host, c.tls, c.header = host, via.tls, via.header(c.header)
				return c.to(f.proxy)
			}
			rec := req(call{path: "/_einsora/open?ticket=" + url.QueryEscape(f.ticket(t))})
			cookies := rec.Result().Cookies()
			if rec.Code != http.StatusOK || len(cookies) != 1 {
				t.Fatalf("open: %d %v", rec.Code, cookies)
			}
			session := cookies[0]
			if session.Name != "__Host-einsora_access" || !session.Secure || !session.HttpOnly || session.Path != "/" ||
				session.Domain != "" || session.SameSite != http.SameSiteStrictMode {
				t.Errorf("session cookie = %+v; want __Host-, Secure, HttpOnly, Path=/, host-only, SameSite=Strict", session)
			}

			own := map[string]string{"Origin": "https://" + host, "Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors"}
			rec = req(call{method: "POST", path: "/api/contents", header: own, cookies: []*http.Cookie{session}})
			if rec.Code != http.StatusOK {
				t.Fatalf("its own page: %d %s", rec.Code, rec.Body)
			}
			got := <-f.seen
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "Forwarded", "Via", "X-Real-Ip"} {
				if v := got.Header.Get(h); v != "" {
					t.Errorf("the workload got %s: %s; want what proxies add dropped", h, v)
				}
			}
			if strings.Contains(strings.ToLower(got.Header.Get("Cookie")), "einsora_access") || got.Host != "localhost" ||
				got.Header.Get("Origin") != "http://localhost" {
				t.Errorf("the workload got Cookie %q, Host %q, Origin %q", got.Header.Get("Cookie"), got.Host, got.Header.Get("Origin"))
			}

			for what, c := range map[string]call{
				"its http:// origin": {method: "POST", path: "/api/contents", cookies: []*http.Cookie{session},
					header: map[string]string{"Origin": "http://" + host}},
				"another workload's page": {method: "POST", path: "/api/contents", cookies: []*http.Cookie{session},
					header: map[string]string{"Origin": "https://w-00000000-0000-4000-8000-000000000000." + wsDomain, "Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors"}},
			} {
				if rec := req(c); rec.Code != http.StatusForbidden {
					t.Errorf("%s: %d; want 403", what, rec.Code)
				}
			}

			// The session under the plain name isn't one, over HTTPS: anything under the domain could set that.
			plain := &http.Cookie{Name: "einsora_access", Value: session.Value}
			if rec := req(call{path: "/lab", cookies: []*http.Cookie{plain}}); rec.Code != http.StatusUnauthorized {
				t.Errorf("the session under the plain name: %d; want 401", rec.Code)
			}
			// Another value beside the real one, planted or stale, doesn't stand in its way.
			planted := &http.Cookie{Name: "__Host-einsora_access", Value: "planted"}
			if rec := req(call{path: "/lab", cookies: []*http.Cookie{planted, session}}); rec.Code != http.StatusOK {
				t.Errorf("with another value first: %d; want the session found", rec.Code)
			} else {
				<-f.seen
			}
		})
	}
}

// A ticket, a session, or an endpoint key crosses only a private connection, as for the API: not
// plain HTTP from another computer, unless the operator allows it, and never through a proxy that
// isn't listed. A refused ticket isn't used up.
func TestConnectionsThatArentPrivate(t *testing.T) {
	f, _ := serving(t, auth.Transport{})
	host := f.under(wsDomain)
	ticket := f.ticket(t)
	for name, c := range map[string]call{
		"plain HTTP from another computer":  {remote: "198.51.100.7:5000"},
		"through a proxy that isn't listed": {header: map[string]string{"X-Forwarded-For": "198.51.100.7", "X-Forwarded-Proto": "https"}},
	} {
		c.host, c.path = host, "/_einsora/open?ticket="+url.QueryEscape(ticket)
		rec := c.to(f.proxy)
		if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 || !strings.Contains(rec.Body.String(), "HTTPS") {
			t.Errorf("%s, opening: %d %v %s; want 403 and no cookie", name, rec.Code, rec.Result().Cookies(), rec.Body)
		}
		c.path = "/v1/models"
		c.header = map[string]string{"Authorization": "Bearer tsk_whatever", "X-Forwarded-For": c.header["X-Forwarded-For"]}
		if c.header["X-Forwarded-For"] == "" {
			delete(c.header, "X-Forwarded-For")
		}
		rec = c.to(f.proxy)
		var body struct {
			Error struct{ Code, Message, RequestID string } `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusForbidden || body.Error.Code != "forbidden" {
			t.Errorf("%s, an endpoint: %d %s; want a 403 in the API's error shape", name, rec.Code, rec.Body)
		}
	}
	// Directly over TLS it's private: the same ticket still opens.
	if rec := (call{host: host, tls: true, remote: "198.51.100.7:5000", path: "/_einsora/open?ticket=" + url.QueryEscape(ticket)}).to(f.proxy); rec.Code != http.StatusOK {
		t.Errorf("the refused ticket, then over HTTPS: %d %s; want it to open", rec.Code, rec.Body)
	}
}

// With the operator's opt-in (EINSORA_INSECURE_HTTP), plain HTTP from another computer opens
// workloads, with the plain cookie: a browser drops a Secure one sent over plain HTTP.
func TestPlainHTTPWhenAllowed(t *testing.T) {
	f, _ := serving(t, auth.Transport{AllowPlainHTTP: true})
	host := f.under(wsDomain)
	rec := (call{host: host, remote: "192.168.1.20:5000", path: "/_einsora/open?ticket=" + url.QueryEscape(f.ticket(t))}).to(f.proxy)
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != "einsora_access" || cookies[0].Secure {
		t.Fatalf("open: %d %+v; want the plain cookie", rec.Code, cookies)
	}
	own := map[string]string{"Origin": "http://" + host}
	if rec := (call{method: "POST", host: host, remote: "192.168.1.20:5000", path: "/api/contents", header: own, cookies: cookies}).to(f.proxy); rec.Code != http.StatusOK {
		t.Errorf("its own page: %d", rec.Code)
	} else {
		<-f.seen
	}
}
