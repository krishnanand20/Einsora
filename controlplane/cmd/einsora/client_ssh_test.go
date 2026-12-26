package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/api"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// TestMain lets this test binary stand in for einsora, which ssh runs to connect.
func TestMain(m *testing.M) {
	if os.Getenv("EINSORA_TEST_AS_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

// sshStack is an API and its access proxy, with a VM, "box", whose sshd is a small SSH server.
type sshStack struct {
	st     store.Store
	tenant uuid.UUID
	vm     uuid.UUID
	key    string // the user's private key, which the VM knows
	notes  string // a directory for the test's own files
	apiURL string
}

type vmTarget struct {
	id   uuid.UUID
	addr string
}

func (vmTarget) Target(_, _ uuid.UUID) (string, func(context.Context) (net.Conn, error), bool) {
	return "", nil, false
}

func (v vmTarget) SSH(_, id uuid.UUID) (func(context.Context) (net.Conn, error), bool) {
	return func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "tcp", v.addr) }, id == v.id
}

func newSSHStack(t *testing.T) *sshStack {
	t.Helper()
	ctx := context.Background()
	s := &sshStack{st: testutil.SeededStore(t), vm: uuid.New(), notes: t.TempDir()}
	machine := uuid.New()
	err := s.st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "acme")
		if err != nil {
			return err
		}
		s.tenant = tn.ID
		if err := q.CreateMachine(ctx, domain.Machine{ID: machine, TenantID: tn.ID, Name: "pc", Region: domain.RegionLocal,
			OS: "linux", Arch: "amd64", CPUs: 8, MemoryMiB: 16384, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}); err != nil {
			return err
		}
		for _, w := range []domain.Workload{
			{ID: s.vm, Name: "box", Kind: domain.KindVM, State: domain.StateRunning, ImageID: "ubuntu-24.04", GPUClass: "cpu-2c-4g"},
			{ID: uuid.New(), Name: "off", Kind: domain.KindVM, State: domain.StateStopped, ImageID: "ubuntu-24.04", GPUClass: "cpu-2c-4g"},
			{ID: uuid.New(), Name: "nb", Kind: domain.KindNotebook, State: domain.StateRunning, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-8g"},
		} {
			w.TenantID, w.GPUCount, w.CreatedBy, w.MachineID, w.Region = tn.ID, 1, "t", machine, domain.RegionLocal
			w.CreatedAt, w.UpdatedAt = testutil.T0, testutil.T0
			if err := q.CreateWorkload(ctx, w); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	proxy := httptest.NewServer(access.New(s.st, vmTarget{s.vm, s.sshd(t)}, log, nil).Serving("localhost", auth.Transport{}))
	t.Cleanup(proxy.Close)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(proxy.URL, "http://"))
	srv := httptest.NewServer(api.New(service.New(s.st, testutil.Catalog(t), nil), auth.Dev{}, log, s.st.Ping).
		WithAccessURL(url.URL{Scheme: "http", Host: "localhost:" + port}).Handler())
	t.Cleanup(srv.Close)
	s.apiURL = srv.URL
	t.Setenv("EINSORA_API_URL", srv.URL)
	t.Setenv("EINSORA_DEV_TENANT", "acme")
	return s
}

// sshd is the VM's SSH server: it lets in "ubuntu" with the stack's key, echoes what `cat` is sent, and
// answers any other command with its text and exit status 3.
func (s *sshStack) sshd(t *testing.T) string {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	s.key = filepath.Join(s.notes, "id")
	if err := os.WriteFile(s.key, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	want, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() != "ubuntu" || !bytes.Equal(k.Marshal(), want.Marshal()) {
			return nil, errors.New("no such user or key")
		}
		return nil, nil //nolint:nilnil // no permissions to add
	}}
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serveSSH(c, cfg)
		}
	}()
	return l.Addr().String()
}

func serveSSH(c net.Conn, cfg *ssh.ServerConfig) {
	defer func() { _ = c.Close() }()
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range reqs {
				var cmd struct{ Text string }
				if r.Type != "exec" || ssh.Unmarshal(r.Payload, &cmd) != nil {
					_ = r.Reply(false, nil)
					continue
				}
				_ = r.Reply(true, nil)
				status := uint32(3)
				if cmd.Text == "cat" {
					_, _ = io.Copy(ch, ch)
					status = 0
				} else {
					_, _ = io.WriteString(ch, "ran "+cmd.Text)
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
				_ = ch.Close()
			}
		}()
	}
}

// own keeps the tests' ssh from the developer's own settings, keys, and known hosts.
func (s *sshStack) own() []string {
	return []string{"-F", "/dev/null", "-i", s.key, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "BatchMode=yes",
		"-o", "UserKnownHostsFile=" + filepath.Join(s.notes, "known")}
}

func (s *sshStack) command(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // this test binary, or ssh
	// A proxy that isn't there: a workload's host on this machine must never go through one.
	cmd.Env = append(os.Environ(), "EINSORA_TEST_AS_MAIN=1", "HTTP_PROXY=http://127.0.0.1:1", "http_proxy=http://127.0.0.1:1")
	return cmd
}

// einsora ssh, with the computer's own ssh: a command's output and exit status, its input, and an entry
// for ssh_config, all through the API, the access proxy, and a WebSocket.
func TestSSHWithTheRealClient(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh isn't installed")
	}
	s := newSSHStack(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := s.command(t, self, append(append([]string{"ssh", "box"}, s.own()...), "uname", "-a")...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || string(out) != "ran uname -a" {
		t.Fatalf("einsora ssh box uname -a = %q, %v; want the command's output and its exit status, 3\n%s", out, err, &stderr)
	}
	known, err := os.ReadFile(filepath.Join(s.notes, "known"))
	if err != nil || !strings.HasPrefix(string(known), "einsora-"+s.vm.String()+" ") {
		t.Errorf("known hosts = %q, %v; want the VM's key, under its ID", known, err)
	}

	sent := make([]byte, 3<<20)
	_, _ = rand.Read(sent)
	cmd = s.command(t, self, append(append([]string{"ssh", "ubuntu@" + s.vm.String()}, s.own()...), "cat")...)
	cmd.Stdin, cmd.Stderr = bytes.NewReader(sent), &stderr
	if out, err := cmd.Output(); err != nil || !bytes.Equal(out, sent) {
		t.Errorf("3 MiB through cat came back as %d bytes, %v\n%s", len(out), err, &stderr)
	}

	var entry bytes.Buffer
	if err := runClient(context.Background(), "ssh", []string{"-config", "box"}, cli{out: &entry}); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(s.notes, "config")
	if err := os.WriteFile(config, entry.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"box.einsora"}, s.own()...)
	args[2] = config // -F
	out, err = s.command(t, "ssh", append(args, "hostname")...).Output()
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || string(out) != "ran hostname" {
		t.Errorf("ssh box.einsora with the entry = %q, %v\n%s", out, err, entry.String())
	}

	// Why it didn't connect is said once by einsora, beside ssh's own message.
	if err := s.st.InTx(context.Background(), func(q store.Queries) error {
		w, err := q.GetWorkload(context.Background(), s.tenant, s.vm)
		if err != nil {
			return err
		}
		return service.Transition(context.Background(), q, &w, domain.StateStopping, "stop requested", testutil.T0)
	}); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	cmd = s.command(t, "ssh", append(args, "hostname")...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), "einsora: ") {
		t.Errorf("to a VM that stopped: %v, saying %q; want einsora's reason", err, &stderr)
	}
}

// What einsora ssh runs: ssh, with the image's user unless another is given, and everything after the
// VM's name passed on as it is.
func TestSSHArguments(t *testing.T) {
	s := newSSHStack(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, err := proxyCommand(self, s.vm.String())
	if err != nil {
		t.Fatal(err)
	}
	host := "einsora-" + s.vm.String()
	run := func(args ...string) (argv []string, err error) {
		err = runClient(context.Background(), "ssh", args, cli{out: io.Discard, exec: func(_ string, a, _ []string) error { argv = a; return nil }})
		return argv, err
	}
	always := []string{"ssh", "-o", "ProxyCommand=" + command, "-o", "StrictHostKeyChecking=accept-new", "-l"}
	if _, err := exec.LookPath("ssh"); err == nil {
		for _, tt := range []struct{ args, want []string }{
			{[]string{"box"}, []string{"ubuntu", host}},
			{[]string{s.vm.String()}, []string{"ubuntu", host}},
			{[]string{"-l", "root", "box"}, []string{"root", host}},
			{[]string{"dev@box"}, []string{"dev", host}},
			{[]string{"-l", "root", "dev@box"}, []string{"root", host}},
			{[]string{"box", "-L", "8888:localhost:8888", "-v", "echo", "$HOME a b"}, []string{"ubuntu", host, "-L", "8888:localhost:8888", "-v", "echo", "$HOME a b"}},
		} {
			got, err := run(tt.args...)
			if err != nil || !slices.Equal(got, append(slices.Clone(always), tt.want...)) {
				t.Errorf("einsora ssh %q runs %q, %v; want … %q", tt.args, got, err, tt.want)
			}
		}
	}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, "which VM?"},
		{[]string{"nb"}, "is a notebook: only VMs have SSH"},
		{[]string{"off"}, "off isn't running, it's stopped"},
		{[]string{"nobody"}, "nobody"},
		{[]string{"-l", "-oProxyCommand=x", "box"}, "isn't a user name"},
		{[]string{"-L", "1:a:1", "box"}, "usage: einsora ssh"},
		{[]string{"-config", "box", "ls"}, `unexpected argument "ls"`},
	} {
		if argv, err := run(tt.args...); err == nil || !strings.Contains(err.Error(), tt.want) || argv != nil {
			t.Errorf("einsora ssh %q: %v, ran %q; want an error with %q", tt.args, err, argv, tt.want)
		}
	}
	var out bytes.Buffer
	if err := runClient(context.Background(), "ssh", []string{"-config", "off"}, cli{out: &out}); err != nil || !strings.HasPrefix(out.String(), "Host off.einsora\n") {
		t.Errorf("an entry for a stopped VM: %q, %v", out.String(), err)
	}
}

// An API can't put an option or a line of its own into ssh's arguments or configuration.
func TestSSHDistrustsTheServer(t *testing.T) {
	const id = "01a16a2a-d622-7d69-94ec-23b0f3327338"
	user, name := "ubuntu", "box"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/catalog" {
			_, _ = io.WriteString(w, `{"images":[{"id":"u","kind":"vm","ssh_user":"`+user+`"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"`+id+`","name":"`+name+`","kind":"vm","state":"running","image_id":"u"}`)
	}))
	defer srv.Close()
	t.Setenv("EINSORA_API_URL", srv.URL)
	config := func() (string, error) {
		var out bytes.Buffer
		err := runClient(context.Background(), "ssh", []string{"-config", id}, cli{out: &out})
		return out.String(), err
	}
	name = `x\n  ProxyCommand evil\nHost *`
	if out, err := config(); err != nil || strings.Contains(out, "evil") || !strings.HasPrefix(out, "Host "+id+".einsora\n") {
		t.Errorf("with a hostile name: %q, %v", out, err)
	}
	name, user = "box", `-oProxyCommand=evil`
	if out, err := config(); err == nil || out != "" {
		t.Errorf("with a hostile user: %q, %v; want an error", out, err)
	}
	user = "" // a catalog of someone's own, without ssh_user
	var out, hint bytes.Buffer
	if err := runClient(context.Background(), "ssh", []string{"-config", id}, cli{out: &out, errOut: &hint}); err != nil ||
		strings.Contains(out.String(), "User ") || !strings.Contains(hint.String(), "-l gives another") {
		t.Errorf("without a user: %q, %v, saying %q; want no User line, and a hint", out.String(), err, hint.String())
	}
	user = `u\n  ProxyCommand evil`
	if out, err := config(); err == nil || out != "" {
		t.Errorf("with a user of two lines: %q, %v; want an error", out, err)
	}
}

// An ssh_config entry names the link on the PATH, which stays when an upgrade replaces what it leads to,
// but only when that's this program.
func TestInstalledPath(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	link := filepath.Join(dir, "einsora")
	if err := os.WriteFile(link, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // another program named einsora
		t.Fatal(err)
	}
	if got, err := installedPath(); err != nil || got != self {
		t.Errorf("with another einsora on the PATH: %q, %v; want %q", got, err, self)
	}
	if err := errors.Join(os.Remove(link), os.Symlink(self, link)); err != nil {
		t.Fatal(err)
	}
	if got, err := installedPath(); err != nil || got != link {
		t.Errorf("with a link to it on the PATH: %q, %v; want %q", got, err, link)
	}
}

// Wherever einsora is installed, the command ssh runs, through a shell, is einsora.
func TestProxyCommandQuotesItsPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), `it's 100% $HOME "b\in"`)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(dir, "einsora")
	if err := os.WriteFile(self, []byte("#!/bin/sh\necho \"$@\"\n"), 0o700); err != nil { //nolint:gosec // it's run below
		t.Fatal(err)
	}
	command, err := proxyCommand(self, "the-id")
	if err != nil {
		t.Fatal(err)
	}
	// ssh takes %% for %, and any other % for a token of its own.
	run := strings.ReplaceAll(command, "%%", "\x00")
	if strings.Contains(run, "%") {
		t.Fatalf("%s has a token of ssh's", command)
	}
	run = strings.ReplaceAll(run, "\x00", "%")
	out, err := exec.CommandContext(context.Background(), "/bin/sh", "-c", "exec "+run).CombinedOutput() //nolint:gosec // what ssh does
	if err != nil || string(out) != "ssh -proxy the-id\n" {
		t.Errorf("%s ran %q, %v", command, out, err)
	}
	if _, err := proxyCommand("/opt/a\nb/einsora", "x"); err == nil {
		t.Error("a path of two lines was accepted")
	}
}
