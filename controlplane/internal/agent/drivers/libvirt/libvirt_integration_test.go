//go:build linux

package libvirt

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// TestRealLibvirtVM boots a real VM with KVM and tries to reach everything a guest mustn't. It needs
// a Linux machine with libvirt, a user in the libvirt group, and internet access:
//
//	EINSORA_TEST_LIBVIRT=1 go test ./internal/agent/drivers/libvirt -run TestRealLibvirtVM -v
//
// EINSORA_TEST_LIBVIRT_IMAGE names a copy of the pinned image, to save downloading it.
// EINSORA_TEST_LIBVIRT_NEIGHBOUR is the address and port of something that listens on a network this
// machine is on, whose addresses are public ("203.0.113.50 8000"): guests mustn't reach that either.
func TestRealLibvirtVM(t *testing.T) {
	if os.Getenv("EINSORA_TEST_LIBVIRT") != "1" {
		t.Skip("set EINSORA_TEST_LIBVIRT=1 to boot a real VM")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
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
	dir, err := os.MkdirTemp("", "lv") // short, for the socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	opts := Options{Root: filepath.Join(dir, "state"), Log: slog.New(slog.NewTextHandler(t.Output(), nil))}
	d, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	const ref = "ubuntu-24.04-20260926"
	if from := os.Getenv("EINSORA_TEST_LIBVIRT_IMAGE"); from != "" {
		if err := copyFile(from, filepath.Join(opts.Root, "images", vmguest.Images[ref][d.arch].SHA256+".img")); err != nil {
			t.Fatal(err)
		}
	}
	w := protocol.Desired{ID: uuid.New(), Mode: protocol.ModeRun, Attempt: 1, Kind: domain.KindVM, Driver: domain.DriverLibvirt,
		Accelerator: domain.AcceleratorCPU, VCPUs: 2, MemoryMiB: 1536, DiskGiB: 12, ImageID: "ubuntu-24.04",
		Runtime: protocol.Runtime{Ref: ref}, SSHPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), StrongIsolation: true}
	n := namesFor(d.instance, w.ID)
	t.Cleanup(func() { // whatever happened, leave nothing behind
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		hv := &conn{socket: "/run/libvirt/libvirt-sock"}
		defer hv.close()
		_, _ = hv.destroyDomain(ctx, w.ID), hv.undefineDomain(ctx, w.ID)
		_ = hv.removeNetwork(ctx, n.network)
		base := prefix(d.instance) + "base-" + vmguest.Images[ref][d.arch].SHA256[:16]
		for _, name := range []string{n.disk, n.seed, base + ".qcow2", base + ".complete"} {
			_ = hv.removeVolume(ctx, name)
		}
		_ = do(ctx, hv, func(lv *golibvirt.Libvirt) error {
			filter, err := lv.NwfilterLookupByName(filterName(d.instance))
			if err != nil {
				return err
			}
			return lv.NwfilterUndefine(filter)
		})
	})
	// A server on this machine that listens everywhere, as many do.
	ln, err := net.Listen("tcp4", "0.0.0.0:0") //nolint:gosec // the guest must not reach it
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "reached\n")
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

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
				if st.ID != w.ID {
					continue
				}
				if st.State != last.State || st.Code != last.Code {
					t.Logf("%6s  %s %s", time.Since(began).Round(time.Second), st.State, st.Code)
				}
				last = st
				if st.State == state {
					return st
				}
				if st.State == protocol.StateFailed {
					t.Fatalf("%s: failed (%s)", what, st.Code)
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("%s: still %s %s", what, last.State, last.Code)
		return last
	}
	run := func(command string) (string, error) {
		t.Helper()
		st, _, err := d.read(w.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := net.Dial("unix", d.socket(st))
		if err != nil {
			return "", err
		}
		_ = raw.SetDeadline(time.Now().Add(2 * time.Minute))
		c, chans, reqs, err := ssh.NewClientConn(raw, "vm", &ssh.ClientConfig{User: "ubuntu", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey()}) //nolint:gosec // a VM this test just made, over its own socket
		if err != nil {
			_ = raw.Close()
			return "", err
		}
		client := ssh.NewClient(c, chans, reqs)
		defer func() { _ = client.Close() }()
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
	must("guest", "cloud-init status --wait >/dev/null; id -un; uname -rm; systemd-detect-virt; nproc; df -BG --output=size / | tail -1")
	must("root", "sudo -n id -u")

	// What a guest needs.
	must("internet", "curl -sS -m 20 -o /dev/null -w '%{http_code}' https://cloud-images.ubuntu.com/")
	must("names", "getent ahostsv4 ubuntu.com | head -1")

	// What it mustn't reach.
	st, _, _ := d.read(w.ID)
	gateway, _ := hosts(st.Subnet)
	targets := map[string]string{"this machine through the gateway": fmt.Sprintf("%s %d", gateway, port)}
	own, err := vmguest.MachineAddresses()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range own {
		if p.IsSingleIP() && !p.Addr().IsLoopback() && p.Addr() != gateway {
			targets["this machine, or its router, at "+p.Addr().String()] = fmt.Sprintf("%s %d", p.Addr(), port)
		}
	}
	if gw := defaultGateway(t); gw != "" {
		targets["the router"] = gw + " 53"
	}
	targets["cloud metadata"] = "169.254.169.254 80"
	if n := os.Getenv("EINSORA_TEST_LIBVIRT_NEIGHBOUR"); n != "" {
		targets["a neighbour with a public address"] = n
		if c, err := net.DialTimeout("tcp", strings.Replace(n, " ", ":", 1), 2*time.Second); err != nil {
			t.Errorf("the neighbour isn't there: %v", err)
		} else {
			_ = c.Close()
		}
	}
	var tries sync.WaitGroup // together: each waits for a timeout
	for what, target := range targets {
		tries.Go(func() {
			if out, err := run("timeout 4 bash -c 'exec 3<>/dev/tcp/" + strings.Replace(target, " ", "/", 1) + " && echo reached'"); err == nil || strings.Contains(out, "reached") { // connecting is enough: most servers wait to be asked
				t.Errorf("the guest reached %s (%s): %s", what, target, out)
			} else {
				t.Logf("blocked: %s (%s): %v", what, target, err)
			}
		})
	}
	tries.Wait()
	// The host does listen there: the same connection works from this machine.
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", gateway, port), 2*time.Second); err != nil {
		t.Errorf("the server the guest was tried against isn't there: %v", err)
	} else {
		_ = c.Close()
	}
	// Frames that aren't IPv4 or ARP don't get past the VM's interface: the bridge receives next to
	// nothing while the guest sends hundreds of them. (Its own DHCP and ARP may still pass.)
	dev := must("interface", "ip -o route show default | awk '{print $5}'")
	received := func() int {
		raw, err := os.ReadFile("/sys/class/net/ein" + st.Run + "/statistics/rx_packets")
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	must("quiet", "sudo systemctl stop systemd-resolved systemd-timesyncd 2>&1; ping -c 1 -W 1 "+gateway.String()+" >/dev/null; sudo ip neigh replace "+gateway.String()+" lladdr 02:00:00:00:00:01 dev "+dev+"; sleep 1")
	before := received()
	sent := must("other frames", "tx() { cat /sys/class/net/"+dev+"/statistics/tx_packets; }; a=$(tx); sudo ping -6 -q -c 200 -i 0.01 -W 1 ff02::1%"+dev+" >/dev/null; "+
		"sudo ip link add link "+dev+" name v9 type vlan id 9; sudo ip addr add 198.51.100.2/24 dev v9; sudo ip link set v9 up; sudo ip neigh replace 198.51.100.1 lladdr 02:00:00:00:00:02 dev v9; "+
		"sudo ping -q -c 200 -i 0.01 -W 1 198.51.100.1 >/dev/null; sudo ip link del v9; echo $(($(tx) - a))")
	if n, err := strconv.Atoi(lastLine(sent)); err != nil || n < 400 {
		t.Errorf("the guest sent only %q frames, so this proves nothing", sent)
	}
	if got := received() - before; got > 20 {
		t.Errorf("%d of the guest's IPv6 and VLAN frames reached the bridge", got)
	} else {
		t.Logf("blocked: IPv6 and VLAN frames (%d other packets meanwhile)", got)
	}
	// Nor do frames, or ARP, that claim another address than the VM's own. Honest ones do, sent the
	// same way.
	_, guestIP := hosts(st.Subnet)
	for _, kind := range []string{"honest", "other-mac", "arp-other-mac", "arp-other-ip"} {
		before := received()
		must(kind+" frames", "sudo python3 - "+strings.Join([]string{dev, kind, guestIP.String(), gateway.String()}, " ")+" <<'EOF'\n"+framesScript+"EOF")
		got := received() - before
		if kind == "honest" && got < 100 || kind != "honest" && got > 20 {
			t.Errorf("%d of the guest's 200 %s frames reached the bridge", got, kind)
		} else {
			t.Logf("%s: %d of 200 frames reached the bridge", kind, got)
		}
	}
	must("noisy again", "sudo ip neigh flush dev "+dev+"; sudo systemctl start systemd-resolved systemd-timesyncd 2>&1; sleep 1")
	if out, err := run("sudo ip addr add 192.0.2.7/24 dev $(ip -o route show default | awk '{print $5}'); timeout 4 curl -sS -m 3 --interface 192.0.2.7 https://cloud-images.ubuntu.com/ -o /dev/null && echo reached"); err == nil || strings.Contains(out, "reached") {
		t.Errorf("the guest sent from an address that isn't its own: %s", out)
	}
	if out, _ := run("getent hosts " + hostName(t)); out != "" {
		t.Errorf("the guest resolved a name from this machine's /etc/hosts: %s", out)
	}

	// A new agent finds it running.
	must("write", "echo kept | tee note && sync")
	d.Close()
	if d, err = New(opts); err != nil {
		t.Fatal(err)
	}
	wait(protocol.StateReady, "adopt")
	must("after an agent restart", "cat note")

	// Stop and start again: the same disk and host keys.
	hostKey := must("host key", "cat /etc/ssh/ssh_host_ed25519_key.pub")
	if err := d.Stop(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	wait(protocol.StateStopped, "stop")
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
		sts, err := d.Statuses(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(sts) == 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	for _, name := range []string{n.disk, n.seed} {
		if path, err := d.hv.volume(ctx, name); err == nil {
			t.Errorf("%s was left behind", path)
		}
	}
	if left, err := d.hv.domains(ctx, prefix(d.instance)); err != nil || len(left) != 0 {
		t.Errorf("VMs left behind: %v %v", left, err)
	}
	if entries, _ := os.ReadDir(d.runs); len(entries) != 0 {
		t.Errorf("run directories left behind: %v", entries)
	}
	t.Logf("%s in all", time.Since(began).Round(time.Second))
}

func copyFile(from, to string) error {
	in, err := os.Open(from) //nolint:gosec // named by whoever runs the test
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // in the test's own directory
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// defaultGateway is this machine's router, from /proc/net/route.
func defaultGateway(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("/proc/net/route")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) > 2 && f[1] == "00000000" {
			var a, b, c, d byte
			if _, err := fmt.Sscanf(f[2], "%02X%02X%02X%02X", &d, &c, &b, &a); err == nil {
				return fmt.Sprintf("%d.%d.%d.%d", a, b, c, d)
			}
		}
	}
	return ""
}

func lastLine(s string) string { return strings.TrimSpace(s[strings.LastIndex(s, "\n")+1:]) }

func hostName(t *testing.T) string {
	t.Helper()
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// framesScript sends 200 broadcast ARP requests from the guest, honest or not.
const framesScript = `
import os, socket, struct, sys, time
dev, kind, ip, gateway = sys.argv[1:]
mac = bytes.fromhex(open("/sys/class/net/%s/address" % dev).read().strip().replace(":", ""))
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
s.bind((dev, 0))
for i in range(200):
    other = b"\x02" + os.urandom(5)
    frame_mac = other if kind == "other-mac" else mac
    arp_mac = other if kind in ("other-mac", "arp-other-mac") else mac
    arp_ip = "198.51.100.%d" % (i + 1) if kind == "arp-other-ip" else ip
    s.send(b"\xff" * 6 + frame_mac + b"\x08\x06" + struct.pack("!HHBBH", 1, 0x0800, 6, 4, 1)
           + arp_mac + socket.inet_aton(arp_ip) + bytes(6) + socket.inet_aton(gateway))
    time.sleep(0.002)
`
