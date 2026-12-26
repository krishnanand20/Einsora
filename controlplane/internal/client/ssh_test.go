package client_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

const vmID = "01a16a2a-d622-7d69-94ec-23b0f3327338"

// vmAPI answers an SSH access request with grant.
func vmAPI(t *testing.T, grant string) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, grant)
	}))
	t.Cleanup(srv.Close)
	return client.FromEnv(func(k string) string {
		return map[string]string{"EINSORA_API_URL": srv.URL, "EINSORA_TOKEN": "tsk_secret"}[k]
	})
}

// The VM's address gets its ticket, and never the API token.
func TestSSHSendsOnlyTheTicket(t *testing.T) {
	seen := make(chan http.Header, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
		_, _ = io.WriteString(c, "SSH-2.0-test\r\n")
		_ = c.Close()
	}))
	defer proxy.Close()
	c := vmAPI(t, `{"url":"`+proxy.URL+`/_einsora/ssh","ticket":"tat_once"}`)
	conn, err := c.SSH(context.Background(), vmID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(conn); err != nil || string(got) != "SSH-2.0-test\r\n" {
		t.Errorf("read %q, %v", got, err)
	}
	_ = conn.Close()
	h := <-seen
	if h.Get("Authorization") != "Bearer tat_once" {
		t.Errorf("Authorization = %q; want the ticket", h.Get("Authorization"))
	}
	for name, values := range h {
		if strings.Contains(strings.Join(values, " "), "tsk_secret") {
			t.Errorf("the API token went to the VM's address, in %s", name)
		}
	}
}

// Names under localhost are this machine's, whether or not its resolver knows them, and no others are.
func TestSSHDialsThisMachinesNamesHere(t *testing.T) {
	for addr, want := range map[string]string{
		"w-" + vmID + ".localhost:8090":  "localhost:8090",
		"W-X.LOCALHOST:80":               "localhost:80",
		"localhost:8090":                 "localhost:8090",
		"w-x.ws.example.net:443":         "w-x.ws.example.net:443",
		"w-x.localhost.evil.example:443": "w-x.localhost.evil.example:443",
		"notlocalhost:80":                "notlocalhost:80",
		"[2001:db8::1]:443":              "[2001:db8::1]:443",
	} {
		if got := client.DialAddr(addr); got != want {
			t.Errorf("%s is dialed at %s; want %s", addr, got, want)
		}
	}
}

// An ID from the API may end up in a file or a command, so it's only ever an ID.
func TestWorkloadIDsAreIDs(t *testing.T) {
	for id, want := range map[string]string{
		vmID:             vmID,
		"{" + vmID + "}": vmID,
		"`" + vmID + "`": vmID, // uuid.Parse takes any characters around one
		"$(evil)":        "",
	} {
		c := vmAPI(t, `{"items":[{"id":"`+id+`","name":"box","state":"running"}]}`)
		if got, err := c.WorkloadID(context.Background(), "box", false); got != want || (err == nil) != (want != "") {
			t.Errorf("the API's ID %q became %q, %v; want %q", id, got, err, want)
		}
	}
}

// What einsora ssh says when it can't connect.
func TestSSHRefusals(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"this VM isn't answering right now","request_id":"r-1"}}`)
		case "/moved":
			http.Redirect(w, r, "https://evil.example/", http.StatusFound)
		default:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<h1>Bad gateway</h1>")
		}
	}))
	defer proxy.Close()
	for name, tt := range map[string]struct{ grant, want string }{
		"the proxy's own reason":     {`{"url":"` + proxy.URL + `/busy","ticket":"tat_x"}`, "isn't answering right now"},
		"another proxy's page":       {`{"url":"` + proxy.URL + `/page","ticket":"tat_x"}`, "answered HTTP 502, not a WebSocket"},
		"a redirect isn't followed":  {`{"url":"` + proxy.URL + `/moved","ticket":"tat_x"}`, "answered HTTP 302, not a WebSocket"},
		"plain HTTP to another host": {`{"url":"http://w-x.lab.invalid:8090/_einsora/ssh","ticket":"tat_x"}`, "refusing to connect to this VM over plain http://"},
		"not an address":             {`{"url":"file:///etc/passwd","ticket":"tat_x"}`, "no usable address"},
		"a notebook":                 {`{"url":"http://localhost/_einsora/open?ticket=tat_x"}`, "isn't a VM"},
	} {
		conn, err := vmAPI(t, tt.grant).SSH(context.Background(), vmID)
		if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "tat_x") {
			t.Errorf("%s: %v; want %q, without the ticket", name, err, tt.want)
		}
		if err == nil {
			_ = conn.Close()
		}
	}
	_, err := vmAPI(t, `{"url":"`+proxy.URL+`/busy","ticket":"tat_x"}`).SSH(context.Background(), vmID)
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable || apiErr.RequestID != "r-1" {
		t.Errorf("the proxy's refusal = %+v; want an APIError with its request ID", err)
	}
}
