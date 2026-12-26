package access

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/redact"
)

// SSH into VMs (ADR-0046): `einsora ssh` opens a WebSocket at the VM's own host with a one-time ticket,
// and the proxy joins it to the VM's sshd, on whichever machine it runs. SSH is encrypted from the
// user's computer to the VM, so the proxy carries bytes it can't read. A connection is a session
// with nothing kept that could open another: it lasts as long as its user may see the VM.

const (
	sshPath = "/_einsora/ssh"
	// How many connections there may be at once: to one VM; to one machine's VMs, which leaves half of
	// its relay's 256 streams to its notebooks and endpoints; to one team's, so it can't take them all;
	// and through this proxy.
	maxSSHPerVM      = 32
	maxSSHPerMachine = 128
	maxSSHPerTeam    = 500
	maxSSH           = 1000
	// sshDial bounds reaching the VM, and sshIdle is how often an idle connection says something, so
	// that proxies and NAT don't drop it.
	sshDial = 10 * time.Second
	sshIdle = 30 * time.Second
)

func (s *Server) ssh(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	requestID := uuid.NewString()
	refuse := func(status int, code, message string) { endpointError(w, status, code, message, requestID) }
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		refuse(http.StatusForbidden, "forbidden", "SSH connections come from `einsora ssh`, not from a web page")
		return
	}
	ticket, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		w.Header().Set("Upgrade", "websocket")
		refuse(http.StatusUpgradeRequired, "invalid_request", "this address is for `einsora ssh`; if that's what you ran, a proxy in between doesn't pass WebSockets on")
		return
	case !ok:
		refuse(http.StatusUnauthorized, "unauthenticated", "an SSH connection needs a ticket: use `einsora ssh`")
		return
	}
	t, vm, err := s.useTicket(r.Context(), ticket)
	switch {
	case domain.IsNotFound(err):
		refuse(http.StatusForbidden, "forbidden", "this ticket has been used or has expired; connect again")
		return
	case err != nil:
		s.log.Error("couldn't use an access ticket", "request_id", requestID, "err", err)
		refuse(http.StatusInternalServerError, "internal", "something went wrong connecting to this VM")
		return
	case t.WorkloadID != id || vm.Kind != domain.KindVM: // another workload's, a notebook's, or a VM's deleted since
		refuse(http.StatusForbidden, "forbidden", "this ticket isn't for this VM")
		return
	}
	dial, ok := s.targets.SSH(vm.MachineID, id)
	if !ok {
		refuse(http.StatusServiceUnavailable, "unavailable", "this VM can't be reached on its machine right now; try again in a moment (if it stays so, update Einsora on that machine)")
		return
	}
	key, why := s.startSSH(t, vm)
	if key == "" {
		refuse(http.StatusServiceUnavailable, "unavailable", why)
		return
	}
	ended := "it closed"
	defer func() { s.end(key, ended) }()
	dialCtx, cancel := context.WithTimeout(r.Context(), sshDial)
	sshd, err := dial(dialCtx)
	cancel()
	if err != nil {
		ended = "the VM didn't answer"
		s.log.Warn("couldn't reach a VM's sshd", "request_id", requestID, "workload", id, "tenant", t.TenantID, "err", redact.Secrets(err.Error()))
		refuse(http.StatusServiceUnavailable, "unavailable", "this VM isn't answering right now; try again in a moment")
		return
	}
	defer func() { _ = sshd.Close() }()
	w.Header().Set("X-Request-ID", requestID)
	// Ending the session closes the connection under the WebSocket, as it does a notebook's, and the VM's.
	ws, err := websocket.Accept(hijackTracker{ResponseWriter: w, track: func(c net.Conn) net.Conn { return s.track(key, sshClient{c, sshd}) }}, r, nil)
	if err != nil { // it has answered
		ended = "it wasn't a WebSocket"
		s.log.Debug("couldn't open a WebSocket for SSH", "request_id", requestID, "workload", id, "err", err)
		return
	}
	s.log.Info("ssh connected", "request_id", requestID, "workload", id, "tenant", t.TenantID, "subject", t.Subject)
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	joinSSH(ctx, ws, sshd, sshIdle)
	s.log.Debug("ssh ended", "request_id", requestID, "workload", id)
}

// startSSH starts a session for one SSH connection, or says why there can't be another.
func (s *Server) startSSH(t domain.AccessTicket, vm domain.Workload) (key, why string) {
	now := s.now().UTC()
	_, key, err := credential.NewToken("") // names the session; nobody is given it
	if err != nil {
		return "", "something went wrong connecting to this VM"
	}
	sess := &session{workload: vm.ID, machine: vm.MachineID, tenant: t.TenantID, user: t.UserID, subject: t.Subject, ssh: true,
		checked: now, conns: map[net.Conn]struct{}{}}
	if t.UserID == uuid.Nil { // no account to check again
		sess.expires = now.Add(sessionTTL)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var all, team, machine, here int
	for _, other := range s.sessions {
		if !other.ssh {
			continue
		}
		all++
		if other.tenant == sess.tenant {
			team++
		}
		if other.machine == sess.machine {
			machine++
		}
		if other.workload == sess.workload {
			here++
		}
	}
	switch {
	case here >= maxSSHPerVM:
		return "", "this VM has too many SSH connections open; close one, or share one with ssh's ControlMaster"
	case machine >= maxSSHPerMachine:
		return "", "the VMs on this VM's machine have too many SSH connections open; close one, or share one with ssh's ControlMaster"
	case team >= maxSSHPerTeam:
		return "", "your team has too many SSH connections open; close one, or share one with ssh's ControlMaster"
	case all >= maxSSH:
		return "", "too many SSH connections are open; try again in a moment"
	}
	s.sessions[key] = sess
	return key, ""
}

// sshClient is the connection under a user's WebSocket, which takes the VM's with it when it closes:
// nothing else would end one whose sshd has stopped reading.
type sshClient struct {
	net.Conn
	sshd net.Conn
}

func (c sshClient) Close() error {
	_ = c.sshd.Close()
	return c.Conn.Close()
}

// joinSSH copies both ways until either side ends, then closes both. What sshd sent before it ended
// has been passed on by then; a client that ended wants nothing more. The WebSocket is closed itself,
// not as the net.Conn around it, which gives up the read under way first, and with it the connection:
// the client could lose sshd's last words. That closes sshd too (sshClient), which ends a write to it.
func joinSSH(ctx context.Context, ws *websocket.Conn, sshd net.Conn, idle time.Duration) {
	client := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	go func() {
		keepAlive(ctx, client, idle)
		_ = sshd.Close()
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(sshd, client)
		_ = sshd.Close()
	}()
	_, _ = io.Copy(client, sshd)
	_ = ws.Close(websocket.StatusNormalClosure, "")
	<-done
}

// keepAlive sends an empty message at every interval until ctx ends or the connection does, so that no
// proxy or NAT on the way takes it for unused. It isn't a ping, whose answer would wait behind the
// data already on its way: a slow link, or a user who paused their terminal, isn't a dead one. TCP
// finds those.
func keepAlive(ctx context.Context, c net.Conn, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if _, err := c.Write(nil); err != nil {
			return
		}
	}
}
