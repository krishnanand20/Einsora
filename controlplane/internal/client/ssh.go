package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// SSH connects to a running VM's sshd through the access proxy (ADR-0046): the API gives a one-time
// ticket, which opens a WebSocket at the VM's own host. The API token never goes there. SSH's own
// encryption is between the caller's ssh and the VM.

const (
	// sshConnect bounds opening the WebSocket, and sshIdle is how often an idle connection says
	// something, as the proxy's end does, so that no proxy or NAT on the way drops it.
	sshConnect = 30 * time.Second
	sshIdle    = 30 * time.Second
)

// SSH opens a connection to VM id's sshd, until ctx ends.
func (c *Client) SSH(ctx context.Context, id string) (net.Conn, error) {
	a, err := c.access(ctx, id)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(a.URL)
	switch {
	case a.Ticket == "":
		return nil, errors.New("that workload isn't a VM")
	case err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http":
		return nil, errors.New("the API gave no usable address for this VM")
	case !c.tokenSafe(u) && !thisMachine(u.Hostname()):
		return nil, fmt.Errorf("refusing to connect to this VM over plain http:// on another machine (%s): EINSORA_ACCESS_URL there should be https://, "+
			"or set EINSORA_INSECURE_HTTP=true", Printable(u.Host))
	}
	hc := &http.Client{Transport: workloadTransport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	dialCtx, cancel := context.WithTimeout(ctx, sshConnect)
	defer cancel()
	ws, resp, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{HTTPClient: hc, //nolint:bodyclose // Dial closes it
		HTTPHeader: http.Header{"Authorization": {"Bearer " + a.Ticket}}})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, refused(resp)
		}
		return nil, fmt.Errorf("connect to %s: %w", Printable(u.Host), err)
	}
	connCtx, stop := context.WithCancel(ctx)
	conn := &sshConn{Conn: websocket.NetConn(connCtx, ws, websocket.MessageBinary), ws: ws, stop: stop}
	go func() { // an empty message, not a ping: a slow answer isn't a dead connection, and TCP finds those
		tick := time.NewTicker(sshIdle)
		defer tick.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-tick.C:
			}
			if _, err := conn.Write(nil); err != nil {
				return
			}
		}
	}()
	return conn, nil
}

// sshConn tells the other end that it's closing, whatever is being read (the net.Conn around a
// WebSocket gives that up first, and the connection with it), and stops keeping it alive.
type sshConn struct {
	net.Conn
	ws   *websocket.Conn
	stop context.CancelFunc
}

func (c *sshConn) Close() error {
	defer c.stop()
	return c.ws.Close(websocket.StatusNormalClosure, "")
}

// refused is the access proxy's answer when it didn't connect: the API's error format, or another
// proxy's page in between.
func refused(resp *http.Response) error {
	var body struct {
		Error struct {
			Code, Message string
			RequestID     string `json:"request_id"`
		}
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(b, &body) != nil || body.Error.Message == "" {
		return fmt.Errorf("the VM's address answered HTTP %d, not a WebSocket: does a proxy in front of it pass WebSockets on?", resp.StatusCode)
	}
	return &APIError{Status: resp.StatusCode, Code: body.Error.Code, Message: body.Error.Message, RequestID: body.Error.RequestID}
}

// thisMachine reports whether host is one of this machine's own names, localhost or any name under
// it (RFC 6761), where workloads open unless EINSORA_ACCESS_URL says otherwise.
func thisMachine(host string) bool {
	host = strings.ToLower(host)
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// workloadTransport reaches workloads' hosts. Browsers take every name under localhost for this
// machine, but not every system's resolver does, so those are connected to here, and never through an
// HTTP proxy.
func workloadTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	proxy, dialer := tr.Proxy, &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		if thisMachine(r.URL.Hostname()) || proxy == nil {
			return nil, nil //nolint:nilnil // no proxy, as http.Transport.Proxy says
		}
		return proxy(r)
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, dialAddr(addr))
	}
	return tr
}

// dialAddr is where to connect for addr: any of this machine's own names is localhost.
func dialAddr(addr string) string {
	if host, port, err := net.SplitHostPort(addr); err == nil && thisMachine(host) {
		return net.JoinHostPort("localhost", port)
	}
	return addr
}
