package libvirt

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

func testDomain(arch string) (string, domainSpec) {
	w := desired()
	s := domainSpec{Names: namesFor("0011223344556677", w.ID), Instance: "0011223344556677", W: w, Arch: arch, DiskPath: "/pool/disk", SeedPath: "/pool/seed",
		MAC: macFor(w.ID), Guest: netip.MustParseAddr("10.213.0.2"), Gateway: netip.MustParseAddr("10.213.0.1"), FilterName: "einsora-0011223344556677-guest"}
	return domainXML(s), s
}

func TestDomainXML(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		raw, s := testDomain(arch)
		var d struct {
			Type   string `xml:"type,attr"`
			Memory int64  `xml:"memory"`
			VCPU   int    `xml:"vcpu"`
			OS     struct {
				Firmware string `xml:"firmware,attr"`
				Type     struct {
					Arch    string `xml:"arch,attr"`
					Machine string `xml:"machine,attr"`
				} `xml:"type"`
			} `xml:"os"`
			CPU struct {
				Features []struct {
					Policy string `xml:"policy,attr"`
					Name   string `xml:"name,attr"`
				} `xml:"feature"`
			} `xml:"cpu"`
			Devices struct {
				All []struct {
					XMLName xml.Name
				} `xml:",any"`
				Interface []struct {
					Type   string `xml:"type,attr"`
					Filter struct {
						Name       string `xml:"filter,attr"`
						Parameters []struct {
							Name  string `xml:"name,attr"`
							Value string `xml:"value,attr"`
						} `xml:"parameter"`
					} `xml:"filterref"`
				} `xml:"interface"`
			} `xml:"devices"`
		}
		if err := xml.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatalf("%s: %v\n%s", arch, err, raw)
		}
		if d.Type != "kvm" || d.Memory != 4096 || d.VCPU != 2 {
			t.Errorf("%s: type %s, %d MiB, %d vCPUs", arch, d.Type, d.Memory, d.VCPU)
		}
		if arch == "arm64" && (d.OS.Type.Arch != "aarch64" || d.OS.Firmware != "efi") ||
			arch == "amd64" && (d.OS.Type.Arch != "x86_64" || len(d.CPU.Features) != 2 || d.CPU.Features[0].Policy != "disable") {
			t.Errorf("%s: %+v %+v", arch, d.OS, d.CPU)
		}
		// Its one interface always has the filter, with its own addresses.
		if n := len(d.Devices.Interface); n != 1 {
			t.Fatalf("%s: %d interfaces", arch, n)
		}
		i := d.Devices.Interface[0]
		if i.Type != "network" || i.Filter.Name != s.FilterName || len(i.Filter.Parameters) != 2 || i.Filter.Parameters[0].Value != "10.213.0.2" {
			t.Errorf("%s: interface %+v", arch, i)
		}
		// And it has no device that isn't expected: nothing that shares files, a screen, or USB.
		allowed := map[string]bool{"disk": true, "controller": true, "serial": true, "console": true, "rng": true, "memballoon": true, "vsock": true}
		for _, dev := range d.Devices.All {
			if !allowed[dev.XMLName.Local] {
				t.Errorf("%s: device %s", arch, dev.XMLName.Local)
			}
		}
		if attempt, _, err := readDomain(raw); err != nil || attempt != 1 {
			t.Errorf("%s: attempt %d, %v", arch, attempt, err)
		}
	}
}

func TestReadDomain(t *testing.T) {
	raw := `<domain><metadata><other:x xmlns:other='https://example.com/' attempt='9'/><einsora:workload xmlns:einsora='https://einsora.com/libvirt/1' instance='a' attempt='3'/></metadata>` +
		`<devices><vsock model='virtio'><cid auto='yes' address='7'/></vsock></devices></domain>`
	if attempt, cid, err := readDomain(raw); attempt != 3 || cid != 7 || err != nil {
		t.Errorf("attempt %d, cid %d, %v", attempt, cid, err)
	}
	if attempt, cid, err := readDomain("<domain/>"); attempt != 0 || cid != 0 || err != nil {
		t.Errorf("attempt %d, cid %d, %v", attempt, cid, err)
	}
	if _, _, err := readDomain("<domain"); err == nil {
		t.Error("broken XML was read")
	}
}

// TestTextIsEscaped: nothing put into a document can add to it.
func TestTextIsEscaped(t *testing.T) {
	_, s := testDomain("amd64")
	s.DiskPath = `/pool/'/><filesystem type='mount'/><x a='`
	if raw := domainXML(s); strings.Contains(raw, "<filesystem") {
		t.Error("a path added a device")
	}
}

func filterRules(t *testing.T, raw string) []string {
	t.Helper()
	if err := xml.Unmarshal([]byte(raw), new(struct{})); err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`(?m)^  <rule .*$`).FindAllString(raw, -1)
}

func TestFilter(t *testing.T) {
	raw := filterXML("f", uuid.New(), []netip.Prefix{netip.MustParsePrefix("203.0.112.0/22")})
	rules := filterRules(t, raw)
	for _, want := range []string{
		"<ip match='no' srcipaddr='$IP'/>", "dstipaddr='10.0.0.0' dstipmask='8'", "dstipaddr='172.16.0.0' dstipmask='12'",
		"dstipaddr='192.168.0.0' dstipmask='16'", "dstipaddr='169.254.0.0' dstipmask='16'", "dstipaddr='100.64.0.0' dstipmask='10'",
		"dstipaddr='127.0.0.0' dstipmask='8'", "dstipaddr='224.0.0.0' dstipmask='4'", "dstipaddr='168.63.129.16'", "dstipaddr='203.0.112.0' dstipmask='22'",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("no rule with %s", want)
		}
	}
	// The last rule drops every other frame. It must match nothing in particular: <all/> looks like
	// a catch-all, but libvirt makes it an iptables rule, and IPv6 and VLAN frames pass.
	if last := rules[len(rules)-1]; last != "  <rule action='drop' direction='inout' priority='1000'></rule>" {
		t.Errorf("the last rule is %s", last)
	}
	// Rules that see only IP, on some hosts only, are never used; and what's accepted comes from a
	// short list, so nothing private is let through before its drop.
	// Nothing leaves under another MAC address, whatever later rules accept.
	if first := rules[0]; first != "  <rule action='drop' direction='out' priority='50'><mac match='no' srcmacaddr='$MAC'/></rule>" {
		t.Errorf("the first rule is %s", first)
	}
	accepted := 0
	for _, rule := range rules {
		if regexp.MustCompile(`<(all|tcp|udp|icmp|sctp|esp|ah|all-ipv6|tcp-ipv6|udp-ipv6)\b`).MatchString(rule) {
			t.Errorf("%s isn't checked on the frame", rule)
		}
		if strings.Contains(rule, "arp'") && strings.Contains(rule, "direction='inout'") {
			t.Errorf("%s lets the guest claim any address", rule)
		}
		if strings.Contains(rule, "action='accept'") {
			accepted++
			if !strings.Contains(rule, "$GATEWAY") && !strings.Contains(rule, "255.255.255.255") && !strings.Contains(rule, "priority='300'") {
				t.Errorf("%s accepts more than DHCP and DNS before the drops", rule)
			}
		}
	}
	if accepted != 7 {
		t.Errorf("%d rules accept, want 7", accepted)
	}
}

func TestPublicNetworks(t *testing.T) {
	var networks []netip.Prefix
	for _, n := range []string{"203.0.113.9/32", "203.0.113.0/24", "192.168.1.4/32", "192.168.1.0/24", "127.0.0.1/8", "::1/128", "2001:db8::/64",
		"198.51.100.2/32", "203.0.113.0/24", "100.100.1.1/32", "10.8.0.0/16", "0.0.0.0/0"} {
		networks = append(networks, netip.MustParsePrefix(n))
	}
	if got := fmt.Sprint(publicNetworks(networks)); got != "[203.0.113.0/24 198.51.100.2/32]" {
		t.Errorf("got %s", got)
	}
}

// The gateway of a rented server is often on none of its networks.
func TestGateways(t *testing.T) {
	const routes = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t010071CB\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"eth0\t010071CB\t00000000\t0005\t0\t0\t100\tFFFFFFFF\t0\t0\t0\n\n"
	if got := fmt.Sprint(gateways(routes)); got != "[203.113.0.1/32]" {
		t.Errorf("got %s", got)
	}
	if got := gateways(""); len(got) != 0 {
		t.Errorf("without routes: %v", got)
	}
}

func TestNetworkXML(t *testing.T) {
	subnet := netip.MustParsePrefix("10.213.0.8/30")
	raw := networkXML("n", "einaabbccdd", "52:54:00:01:02:03", uuid.New(), subnet)
	for _, want := range []string{"<forward mode='nat'/>", "<bridge name='einaabbccdd'", "<ip address='10.213.0.9' prefix='30'>", "start='10.213.0.10' end='10.213.0.10'",
		"mac='52:54:00:01:02:03' ip='10.213.0.10'", "value='no-hosts'", "value='stop-dns-rebind'"} {
		if !strings.Contains(raw, want) {
			t.Errorf("no %s in\n%s", want, raw)
		}
	}
	if err := xml.Unmarshal([]byte(raw), new(struct{})); err != nil {
		t.Error(err)
	}
	if len("ein"+"aabbccdd") > 15 {
		t.Error("Linux allows interface names of at most 15 bytes")
	}
}

func TestCloudConfig(t *testing.T) {
	key := "ssh-ed25519 AAAA me@laptop\", \"runcmd\": [\"evil\"]"
	raw, err := cloudConfig(key)
	if err != nil {
		t.Fatal(err)
	}
	body, ok := strings.CutPrefix(raw, "#cloud-config\n")
	if !ok {
		t.Fatal("cloud-init reads it only with its first line")
	}
	var c struct {
		Keys   []string `json:"ssh_authorized_keys"`
		Pwauth bool     `json:"ssh_pwauth"`
		Files  []struct {
			Path string `json:"path"`
		} `json:"write_files"`
		Run [][]string `json:"runcmd"`
	}
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Keys) != 1 || c.Keys[0] != key || c.Pwauth || len(c.Files) != 2 || len(c.Run) != 2 {
		t.Errorf("%+v", c)
	}
}

// TestSeedISO reads the image back the way the format says to: volume descriptor, root directory,
// files.
func TestSeedISO(t *testing.T) {
	big := strings.Repeat("0123456789abcdef", 300) // more than two sectors
	at := time.Date(2026, 12, 25, 10, 20, 30, 0, time.UTC)
	img, err := seedISO([]seedFile{{"user-data", []byte(big)}, {"meta-data", []byte("{}\n")}, {"empty", nil}}, at)
	if err != nil {
		t.Fatal(err)
	}
	pvd := img[16*sector:]
	if string(pvd[1:6]) != "CD001" || strings.TrimSpace(string(pvd[40:72])) != "cidata" {
		t.Errorf("descriptor %q, label %q", pvd[1:6], pvd[40:72])
	}
	le := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 | int(b[3])<<24 }
	if le(pvd[80:])*sector != len(img) {
		t.Errorf("it says it has %d sectors, of %d bytes", le(pvd[80:]), len(img))
	}
	dir := img[le(pvd[156+2:])*sector:]
	got, order := map[string]string{}, []string{}
	for i := 0; dir[i] != 0; i += int(dir[i]) {
		r := dir[i:]
		name := string(r[33 : 33+int(r[32])])
		if name == "\x00" || name == "\x01" {
			continue
		}
		start, size := le(r[2:])*sector, le(r[10:])
		got[name] = string(img[start : start+size])
		order = append(order, name)
	}
	if got["user-data;1"] != big || got["meta-data;1"] != "{}\n" || got["empty;1"] != "" || strings.Join(order, " ") != "empty;1 meta-data;1 user-data;1" {
		t.Errorf("files %v", order)
	}
	for _, name := range []string{"", "a/b", "a;1", strings.Repeat("x", 31)} {
		if _, err := seedISO([]seedFile{{name, nil}}, at); err == nil {
			t.Errorf("a file named %q was accepted", name)
		}
	}
}

func TestCheckCapabilities(t *testing.T) {
	for raw, ok := range map[string]bool{
		"<domainCapabilities><domain>kvm</domain><devices><vsock supported='yes'/></devices></domainCapabilities>": true,
		"<domainCapabilities><domain>kvm</domain></domainCapabilities>":                                            true,
		"<domainCapabilities><domain>kvm</domain><devices><vsock supported='no'/></devices></domainCapabilities>":  false,
		"<domainCapabilities><domain>qemu</domain></domainCapabilities>":                                           false,
		"nonsense": false,
	} {
		if err := checkCapabilities(raw); (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// TestCatalogImages: every VM image the catalog gives this driver is in its table, for both
// architectures, with a hash and a dated URL.
func TestCatalogImages(t *testing.T) {
	cat, err := catalog.Load("")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, img := range cat.Images {
		for _, r := range img.Runtimes {
			ref := r.DriverRefs[domain.DriverLibvirt]
			if ref == "" {
				continue
			}
			found++
			for _, arch := range []string{"amd64", "arm64"} {
				i := images[ref][arch]
				if len(i.SHA256) != 64 || !strings.HasPrefix(i.URL, "https://") || strings.Contains(i.URL, "/release/") {
					t.Errorf("image %s on %s: %+v", ref, arch, i)
				}
			}
			w := desired()
			w.DiskGiB = img.RootDiskGiB
			if err := validateDesired(w); err != nil {
				t.Errorf("image %s: %v", img.ID, err)
			}
		}
	}
	if found == 0 {
		t.Error("the catalog has no image for libvirt")
	}
}

var _ io.Reader = contextReader{}
