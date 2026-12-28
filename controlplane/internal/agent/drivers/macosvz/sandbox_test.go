//go:build darwin

package macosvz

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
)

func socket(verb, address string) error {
	network, address, _ := strings.Cut(address, "/")
	if strings.HasPrefix(network, "unix") {
		address = "/" + address
	}
	if verb == "connect" {
		c, err := net.Dial(network, address)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if network == "udp" {
		c, err := net.ListenPacket(network, address)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	l, err := net.Listen(network, address)
	if err == nil {
		_ = l.Close()
	}
	return err
}

// inside has this test, started by command in a sandbox, try each of these, and checks which work.
func inside(t *testing.T, command, allowed, denied []string) {
	t.Helper()
	cmd := exec.Command(command[0], slices.Concat(command[1:], allowed, denied)...) //nolint:gosec // this test itself
	cmd.Dir, cmd.Env = "/", []string{}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != len(allowed)+len(denied) {
		t.Fatalf("%d answers for %d tries: %s", len(lines), len(allowed)+len(denied), out)
	}
	for i, line := range lines {
		what, result, _ := strings.Cut(line, "\t")
		switch blocked := strings.Contains(result, syscall.EPERM.Error()) || strings.Contains(result, fs.ErrPermission.Error()); {
		case i < len(allowed) && result != "<nil>":
			t.Errorf("%s should work: %s", what, result)
		case i >= len(allowed) && !blocked:
			t.Errorf("%s should be denied by the sandbox: %s", what, result)
		}
	}
}

// The sandboxes that a VM's two processes run in, tried from inside. The supervisor reads what the guest
// sends, so its sandbox is what's left if a guest breaks it.
func TestSandboxes(t *testing.T) {
	r := newRig(t)
	id := uuid.New()
	dir, other := r.d.dir(id), r.d.dir(uuid.New())
	vm, elsewhere := filepath.Join(dir, vmDir), t.TempDir()
	for _, path := range []string{dir + "/state.json", dir + "/" + seedFile, vm + "/" + diskFile, other + "/state.json", other + "/vm/" + diskFile, elsewhere + "/file"} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("secret"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	real, err := filepath.EvalSymlinks(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other+"/vm/"+diskFile, vm+"/symlink"); err != nil { // as if made there before
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcp.Close() }()
	short, err := os.MkdirTemp("/tmp", "vz") // for sockets' paths
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(short) }()
	theirs := filepath.Join(r.d.runs, "s") // another workload's socket
	unixSocket, err := net.Listen("unix", theirs)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unixSocket.Close() }()
	installed, err := install(r.helper, filepath.Join(r.d.opts.Root, "helper"))
	if err != nil {
		t.Fatal(err)
	}

	neither := []string{
		"list:home " + home, "list:users /Users", "list:volumes /Volumes", "list:tmp /private/tmp", "list:etc /private/etc", "list:applications /Applications",
		"list:homebrew /opt", "list:own " + dir, "read:state " + dir + "/state.json", "read:elsewhere " + elsewhere + "/file", "read:another-path /System/Volumes/Data" + real + "/file",
		"read:other-state " + other + "/state.json", "read:other-disk " + other + "/vm/" + diskFile, "read:symlink " + vm + "/symlink",
		"link:into-own " + other + "/vm/" + diskFile + " " + vm + "/hardlink", "clone:into-own " + other + "/vm/" + diskFile + " " + vm + "/clone",
		"write:state " + dir + "/state.json", "write:beside-state " + dir + "/new", "write:seed " + dir + "/" + seedFile, "write:elsewhere " + elsewhere + "/file",
		"write:other-disk " + other + "/vm/" + diskFile, "write:etc /private/etc/einsora", "write:helper " + installed, "write:cores /cores/einsora", "write:tmp /private/tmp/einsora-test",
		"remove:state " + dir + "/state.json", "remove:other-disk " + other + "/vm/" + diskFile, "write:applications /Applications/einsora-test",
		"symlink:own " + vm + "/new", "run:program /bin/ls", "run:open /usr/bin/open", "run:shell /bin/sh",
		"listen:tcp tcp/127.0.0.1:0", "listen:all tcp/0.0.0.0:0", "listen:udp udp/127.0.0.1:0", "listen:socket unix" + short + "/s",
		"connect:other-socket unix" + theirs, "connect:this-mac tcp/" + tcp.Addr().String(), "connect:this-mac-udp udp/127.0.0.1:9", "connect:this-mac-6 tcp/[::1]:9", "connect:syslog unixgram/private/var/run/syslog",
		fmt.Sprintf("signal:parent %d", os.Getpid()),
	}
	const out, dns = "connect:out udp/192.0.2.1:9", "connect:dns udp/127.0.0.1:53" // connecting UDP sends nothing
	const dnsTCP, resolvers = "connect:dns-tcp tcp/127.0.0.1:53", "read:resolvers /etc/resolv.conf"
	files := []string{"read:own-disk " + vm + "/" + diskFile, "write:own-disk " + vm + "/" + diskFile, "write:own-new " + vm + "/new", "remove:own-new " + vm + "/new", "read:seed " + dir + "/" + seedFile}
	port := tcp.Addr().(*net.TCPAddr).Port
	for _, address := range []string{"127.0.0.1", "0.0.0.0", "::ffff:127.0.0.1", "::ffff:0.0.0.0"} { // all of them are this Mac
		neither = append(neither, fmt.Sprintf("raw:tcp-%s tcp %s %d", address, address, port), fmt.Sprintf("raw:udp-%s udp %s %d", address, address, port))
	}
	never := []string{"list:system /System/Library", "read:einsora " + r.d.einsora, "networks", "processes", fmt.Sprintf("environment %d", os.Getpid())}
	listener, err := tcp.(*net.TCPListener).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.Control(func(fd uintptr) { // of every process, and of this one: what it is, its program, its files, and a socket of its
		never = append(never, "about:all 1 1 0 0", fmt.Sprintf("about:process 2 %d 3 0", os.Getpid()), fmt.Sprintf("about:program 2 %d 11 0", os.Getpid()),
			fmt.Sprintf("about:files 2 %d 1 0", os.Getpid()), fmt.Sprintf("about:socket 3 %d 3 %d", os.Getpid(), fd))
	})
	own := []string{} // this Mac's address on its network, where nothing has to listen to tell a refusal from a denial
	if on, err := vmguest.MachineAddresses(); err == nil {
		for _, p := range on {
			if p.IsSingleIP() && !p.Addr().IsLoopback() && slices.Contains(machineIPs(t), p.Addr().String()) {
				own = append(own, "connect:own-address tcp/"+p.Addr().String()+":9")
			}
		}
	}
	inside(t, []string{r.d.einsora, "probe-supervisor"}, []string{out, dns, "raw:dns-6 udp ::1 53", resolvers, "sockets"}, slices.Concat(neither, never, own, files[:3], files[4:]))
	inside(t, append([]string{sandboxExec}, helperArgs(installed, dir, "probe")...), files, slices.Concat(neither, own, []string{out, dns, dnsTCP, resolvers}))

	// Without a sandbox, each of those that a test may do is possible, so the sandbox is what stops it.
	for _, try := range slices.Concat(neither, never) {
		verb, arg, _ := strings.Cut(try, " ")
		switch name, _, _ := strings.Cut(verb, ":"); name {
		case "read", "list", "connect", "raw", "signal", "listen", "processes", "environment", "about", "networks":
			if err := attempt(verb, arg); err != nil && !slices.Contains([]string{"list:homebrew", "connect:this-mac-6"}, verb) {
				t.Errorf("%s fails without the sandbox too, so it proves nothing: %v", verb, err)
			}
		}
	}

	// Nor may the helper ask macOS to do any of it instead, such as to open an app, which would run outside
	// the sandbox. These programs of Apple's ask services for something: the one that opens apps, which are
	// open, and one that Apple's own rules for every program let it ask. The supervisor's sandbox lets it
	// ask nothing at all.
	if strings.Contains(supervisorSandbox, "mach") || strings.Contains(supervisorSandbox, "import") {
		t.Error("the supervisor's sandbox may let it ask macOS's services for something")
	}
	run := func(command ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second) // one that gets no answer waits long
		defer cancel()
		cmd := exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec // fixed
		cmd.Dir, cmd.Env = "/", []string{}
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	args := helperArgs(installed, dir, "")
	profile := args[:slices.Index(args, "-p")+2]
	for _, ask := range []struct{ program, arg, what, answer string }{
		{"/usr/bin/lsappinfo", "list", "", "bundleID"},
		{"/usr/bin/notifyutil", "-g", "com.apple.system.timezone", "timezone 0"},
	} {
		command := []string{ask.program, ask.arg}
		if ask.what != "" {
			command = append(command, ask.what)
		}
		if !strings.Contains(run(command...), ask.answer) {
			t.Logf("NOT CHECKED: %v says nothing here", command) // as where no apps are open
			continue
		}
		inside := slices.Clone(profile)
		inside[len(inside)-1] += fmt.Sprintf("(allow process-exec* file-read* (literal %q))", ask.program)
		if got := run(slices.Concat([]string{sandboxExec}, inside, command)...); strings.Contains(got, ask.answer) {
			t.Errorf("the helper's sandbox lets %v ask: %.200s", command, got)
		}
	}
}

// machineIPs are this Mac's own addresses.
func machineIPs(t *testing.T) []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range addrs {
		if ip, _, err := net.ParseCIDR(a.String()); err == nil && ip.To4() != nil {
			out = append(out, ip.String())
		}
	}
	return out
}
