package libvirt

import (
	"encoding/xml"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

func testDomain(arch string) (string, domainSpec) {
	w := desired()
	s := domainSpec{Names: namesFor("0011223344556677", w.ID), Instance: "0011223344556677", W: w, Arch: arch, DiskPath: "/pool/disk", SeedPath: "/pool/seed",
		MAC: vmguest.MAC(w.ID), Guest: netip.MustParseAddr("10.213.0.2"), Gateway: netip.MustParseAddr("10.213.0.1"), FilterName: "einsora-0011223344556677-guest"}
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
				i := vmguest.Images[ref][arch]
				if len(i.SHA256) != 64 || !strings.HasPrefix(i.URL, "https://") || strings.Contains(i.URL, "/release/") {
					t.Errorf("image %s on %s: %+v", ref, arch, i)
				}
			}
			w := desired()
			w.DiskGiB = img.RootDiskGiB
			if err := vmguest.Validate(w); err != nil {
				t.Errorf("image %s: %v", img.ID, err)
			}
		}
	}
	if found == 0 {
		t.Error("the catalog has no image for libvirt")
	}
}
