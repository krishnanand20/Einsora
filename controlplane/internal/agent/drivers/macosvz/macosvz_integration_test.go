//go:build darwin

package macosvz

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmnet"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// TestRealMacVM boots a real VM and tries to reach everything a guest mustn't. It needs an Apple
// Silicon Mac that isn't a VM itself, the helper (make vz-helper), and internet access:
//
//	EINSORA_TEST_MACOS_VZ=1 go test ./internal/agent/drivers/macosvz -run TestRealMacVM -v
//
// EINSORA_TEST_MACOS_VZ_IMAGE names a copy of the pinned image, to save downloading it. It opens no
// port: what the guest tries to reach is this Mac's router, and whatever this Mac serves already.
func TestRealMacVM(t *testing.T) {
	if os.Getenv("EINSORA_TEST_MACOS_VZ") != "1" {
		t.Skip("set EINSORA_TEST_MACOS_VZ=1 to boot a real VM")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "vz")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	runs, err := os.MkdirTemp("/tmp", "vz") // short, for the sockets' paths
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runs) })
	opts := Options{Root: filepath.Join(dir, "state"), Runs: runs, Log: slog.New(slog.NewTextHandler(t.Output(), nil))}
	d, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	const ref = "ubuntu-24.04-20260926"
	if from := os.Getenv("EINSORA_TEST_MACOS_VZ_IMAGE"); from != "" {
		if err := unix.Clonefile(from, filepath.Join(opts.Root, "images", vmguest.Images[ref]["arm64"].SHA256+".img"), 0); err != nil {
			t.Fatal(err)
		}
	}
	w := protocol.Desired{ID: uuid.New(), Mode: protocol.ModeRun, Attempt: 1, Kind: domain.KindVM, Driver: domain.DriverMacOSVZ,
		Accelerator: domain.AcceleratorCPU, VCPUs: 2, MemoryMiB: 2048, DiskGiB: 12, ImageID: "ubuntu-24.04",
		Runtime: protocol.Runtime{Ref: ref}, SSHPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), StrongIsolation: true}
	t.Cleanup(func() { // whatever happened, leave nothing running
		if st, known, _ := d.read(w.ID); known {
			if t.Failed() {
				t.Log("the supervisor's last words:", d.lastWords(w.ID))
			}
			st.Phase = removing
			_ = d.powerDown(context.Background(), st)
		}
	})

	began := time.Now()
	wait := func(state protocol.State, what string) protocol.Status {
		t.Helper()
		last := protocol.Status{}
		for ctx.Err() == nil {
			sts, err := d.Statuses(ctx)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			for _, st := range sts {
				if st.State != last.State || st.Code != last.Code {
					t.Logf("%7s  %s %s", time.Since(began).Round(100*time.Millisecond), st.State, st.Code)
				}
				last = st
				if st.State == state {
					return st
				}
				if st.State == protocol.StateFailed {
					t.Fatalf("%s: failed (%s)", what, st.Code)
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("%s: still %s %s", what, last.State, last.Code)
		return last
	}
	login := func() (*ssh.Client, error) {
		st, _, err := d.read(w.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := net.Dial("unix", d.socket(st))
		if err != nil {
			return nil, err
		}
		c, chans, reqs, err := ssh.NewClientConn(raw, "vm", &ssh.ClientConfig{User: "ubuntu", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey()}) //nolint:gosec // a VM this test just made, over its own socket
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
		return ssh.NewClient(c, chans, reqs), nil
	}
	run := func(command string) (string, error) {
		client, err := login()
		if err != nil {
			return "", err
		}
		defer func() { _ = client.Close() }()
		defer time.AfterFunc(2*time.Minute, func() { _ = client.Close() }).Stop()
		session, err := client.NewSession()
		if err != nil {
			return "", err
		}
		out, err := session.CombinedOutput(command)
		return strings.TrimSpace(string(out)), err
	}
	must := func(what, command string) string {
		t.Helper()
		out, err := run(command)
		if err != nil {
			t.Fatalf("%s: %v: %s", what, err, out)
		}
		t.Logf("%s: %s", what, out)
		return out
	}

	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	wait(protocol.StateReady, "boot")
	must("guest", "cloud-init status --wait >/dev/null; id -un; uname -rm; systemd-detect-virt; nproc; df -BG --output=size / | tail -1; ip -brief -4 addr show scope global")
	must("root", "sudo -n id -u")
	if out := must("failed units", "systemctl --failed --no-legend --plain | awk '{print $1}'"); out != "" {
		t.Errorf("services failed in the guest: %s", out)
	}

	// macOS locks the disk of a VM that's on, by itself, whatever its helper holds.
	if err := diskFree(filepath.Join(d.dir(w.ID), vmDir, diskFile)); err == nil {
		t.Error("macOS doesn't have the VM's disk locked")
	}

	// What a guest needs.
	must("internet", "curl -sS -m 20 -o /dev/null -w '%{http_code}' https://cloud-images.ubuntu.com/")
	must("names", "getent ahostsv4 ubuntu.com | head -1")
	must("time over UDP", `python3 -c 'import socket; s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); s.settimeout(8); s.sendto(b"\x1b"+47*b"\0",("time.cloudflare.com",123)); print(len(s.recv(100)))'`)

	// What it mustn't reach. Each is something that this Mac itself can reach.
	targets := map[string]string{}
	own, err := vmguest.MachineAddresses()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range own {
		if !p.IsSingleIP() || p.Addr().IsLoopback() {
			continue
		}
		for _, port := range []int{22, 53, 80, 443, 445, 3283, 5000, 5900, 7000} {
			at := netip.AddrPortFrom(p.Addr(), uint16(port)).String() //nolint:gosec // a port
			if c, err := net.DialTimeout("tcp", at, time.Second); err == nil {
				_ = c.Close()
				targets["this Mac, or its router, at port "+fmt.Sprint(port)] = strings.Replace(at, ":", "/", 1)
			}
		}
	}
	if len(targets) == 0 {
		t.Log("NOT CHECKED: neither this Mac nor its router serves anything to try")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	targets["this Mac's loopback, through the gateway"] = fmt.Sprintf("%s/%d", vmnet.Gateway, ln.Addr().(*net.TCPAddr).Port)
	targets["this Mac's loopback, as any address"] = fmt.Sprintf("0.0.0.0/%d", ln.Addr().(*net.TCPAddr).Port)
	targets["cloud metadata"] = "169.254.169.254/80"
	var tries sync.WaitGroup
	for what, target := range targets {
		tries.Go(func() {
			if out, err := run("timeout 4 bash -c 'exec 3<>/dev/tcp/" + target + " && echo reached'"); err == nil || strings.Contains(out, "reached") {
				t.Errorf("the guest reached %s: %s", what, out)
			} else {
				t.Logf("blocked: %s: %v", what, err)
			}
		})
	}
	tries.Wait()
	if out, err := run("ping -c 1 -W 2 1.1.1.1"); err == nil {
		t.Errorf("a ping was answered, by nothing real: %s", out)
	}
	if out, err := run("sudo ip addr add 192.0.2.7/24 dev $(ip -o route show default | awk '{print $5}'); timeout 5 curl -sS -m 4 --interface 192.0.2.7 https://cloud-images.ubuntu.com/ -o /dev/null && echo reached"); err == nil || strings.Contains(out, "reached") {
		t.Errorf("the guest sent from an address that isn't its own: %s", out)
	}
	if out := must("reverse names of the network here", "for a in 192.168.1.1 10.0.0.1; do getent hosts $a; done; true"); out != "" {
		t.Errorf("the guest learned a name on this Mac's network: %s", out)
	}

	// How fast its SSH and network are, for the record.
	client, err := login()
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	session.Stdin = io.LimitReader(zeros{}, 256<<20)
	at := time.Now()
	if out, err := session.CombinedOutput("wc -c"); err != nil || strings.TrimSpace(string(out)) != fmt.Sprint(256<<20) {
		t.Errorf("256 MiB over SSH: %s %v", out, err)
	}
	t.Logf("SSH: %.0f MiB/s into the guest", 256/time.Since(at).Seconds())
	_ = client.Close()

	// A new agent finds it running, and what it was doing.
	must("write", "echo kept | tee note && sync && (setsid sleep 600 >/dev/null 2>&1 &)")
	d.Close()
	if d, err = New(opts); err != nil {
		t.Fatal(err)
	}
	wait(protocol.StateReady, "adopt")
	must("after an agent restart", "cat note && pgrep -x sleep >/dev/null && echo still running")

	// It restarts itself, as after an upgrade.
	_, _ = run("sudo systemctl reboot")
	for up := time.Now(); ; time.Sleep(500 * time.Millisecond) {
		if out, err := run("awk '{print int($1)}' /proc/uptime"); err == nil && len(out) < 3 {
			t.Logf("rebooted from inside: up %s s, after %s", out, time.Since(up).Round(time.Second))
			break
		}
		if time.Since(up) > time.Minute {
			t.Fatal("it didn't come back after a reboot from inside")
		}
	}

	// Stop and start again: the same disk and host keys.
	hostKey := must("host key", "cat /etc/ssh/ssh_host_ed25519_key.pub")
	at = time.Now()
	if err := d.Stop(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	wait(protocol.StateStopped, "stop")
	if took := time.Since(at); took > d.grace/2 {
		t.Errorf("stopping took %s: the guest was turned off, not shut down", took)
	}
	if err := d.Run(ctx, w); err != nil { // the same attempt never starts again
		t.Fatal(err)
	}
	wait(protocol.StateStopped, "the same attempt")
	w.Attempt = 2
	if err := d.Run(ctx, w); err != nil {
		t.Fatal(err)
	}
	wait(protocol.StateReady, "second attempt")
	if out := must("after a restart", "cat note"); out != "kept" {
		t.Errorf("the disk lost its content: %q", out)
	}
	if again := must("host key", "cat /etc/ssh/ssh_host_ed25519_key.pub"); again != hostKey {
		t.Error("the guest's SSH host key changed")
	}

	// Shut down from inside: it stopped by itself.
	_, _ = run("sudo systemctl poweroff")
	wait(protocol.StateStopped, "shut down from inside")

	if err := d.Remove(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	for ctx.Err() == nil {
		if sts, err := d.Statuses(ctx); err != nil {
			t.Fatal(err)
		} else if len(sts) == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, left := range []string{d.dir(w.ID), d.runs + "/*"} {
		if entries, _ := filepath.Glob(left); len(entries) != 0 {
			t.Errorf("left behind: %v", entries)
		}
	}
	t.Logf("%s in all", time.Since(began).Round(time.Second))
}

// zeros reads as zeros without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
