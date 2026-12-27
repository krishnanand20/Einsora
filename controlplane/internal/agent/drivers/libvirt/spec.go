package libvirt

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/netip"
	"strings"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/vmguest"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// Everything libvirt is given is built here, by plain functions, and tested as data. Names come from
// this installation and the workload's ID, so a VM's parts can be found without the driver's state.

const (
	poolName = "einsora"
	// poolPath is where a new pool keeps its disks, beside libvirt's own. An operator who wants them
	// on another disk defines a pool called einsora first.
	poolPath = "/var/lib/libvirt/images/einsora"
	// metadataNS marks a domain as Einsora's, with the attempt it was started for.
	metadataNS = "https://einsora.com/libvirt/1"
	sshPort    = 22 // the vsock port the guest's sshd is served on (sshSocketUnit)
)

// names are the libvirt objects of one workload.
type names struct{ domain, network, disk, seed string }

func namesFor(instance string, id uuid.UUID) names {
	base := prefix(instance) + id.String()
	return names{domain: base, network: base, disk: base + ".qcow2", seed: base + "-seed.iso"}
}

func prefix(instance string) string { return "einsora-" + instance + "-" }

func filterName(instance string) string { return prefix(instance) + "guest" }

// domainSpec is what a domain is built from.
type domainSpec struct {
	Names          names
	Instance       string
	W              protocol.Desired
	Arch           string // as Go names it: amd64 or arm64
	DiskPath       string
	SeedPath       string
	MAC            string
	Guest, Gateway netip.Addr
	FilterName     string
}

// text escapes s for XML. Every value put into a document below goes through it.
func text(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s)) // writing to a buffer can't fail
	return b.String()
}

// domainXML is the VM: virtio disk and network, a serial console for the machine's owner, vsock for
// SSH, and nothing else. libvirt adds its own confinement (AppArmor or SELinux) to every domain.
func domainXML(s domainSpec) string {
	arch, machine, features, firmware := "x86_64", "q35", "<acpi/><apic/>", ""
	cpu := "<cpu mode='host-passthrough' check='none' migratable='off'>"
	for _, f := range []string{"vmx", "svm"} { // no VMs inside the VM: that exposes much more of the host's kernel
		cpu += "<feature policy='disable' name='" + f + "'/>"
	}
	cpu += "</cpu>"
	if s.Arch == "arm64" {
		arch, machine, features, firmware = "aarch64", "virt", "<acpi/>", " firmware='efi'"
		cpu = "<cpu mode='host-passthrough' check='none'/>"
	}
	return fmt.Sprintf(`<domain type='kvm'>
  <name>%[1]s</name>
  <uuid>%[2]s</uuid>
  <metadata><einsora:workload xmlns:einsora='%[3]s' instance='%[4]s' attempt='%[5]d'/></metadata>
  <memory unit='MiB'>%[6]d</memory>
  <vcpu placement='static'>%[7]d</vcpu>
  <os%[8]s><type arch='%[9]s' machine='%[10]s'>hvm</type><boot dev='hd'/></os>
  <features>%[11]s</features>
  %[12]s
  <clock offset='utc'/>
  <on_poweroff>destroy</on_poweroff>
  <on_reboot>restart</on_reboot>
  <on_crash>destroy</on_crash>
  <devices>
    <disk type='file' device='disk'>
      <driver name='qemu' type='qcow2' error_policy='enospace' discard='unmap'/>
      <source file='%[13]s'/>
      <target dev='vda' bus='virtio'/>
    </disk>
    <disk type='file' device='disk'>
      <driver name='qemu' type='raw'/>
      <source file='%[14]s'/>
      <target dev='vdb' bus='virtio'/>
      <readonly/>
    </disk>
    <interface type='network'>
      <mac address='%[15]s'/>
      <source network='%[16]s'/>
      <model type='virtio'/>
      <filterref filter='%[17]s'>
        <parameter name='IP' value='%[18]s'/>
        <parameter name='GATEWAY' value='%[19]s'/>
      </filterref>
      <rom enabled='no'/>
    </interface>
    <controller type='usb' model='none'/>
    <serial type='pty'/>
    <console type='pty'/>
    <rng model='virtio'><backend model='random'>/dev/urandom</backend></rng>
    <memballoon model='none'/>
    <vsock model='virtio'><cid auto='yes'/></vsock>
  </devices>
</domain>
`, text(s.Names.domain), s.W.ID, metadataNS, text(s.Instance), s.W.Attempt, s.W.MemoryMiB, s.W.VCPUs, firmware, arch, machine,
		features, cpu, text(s.DiskPath), text(s.SeedPath), text(s.MAC), text(s.Names.network), text(s.FilterName), s.Guest, s.Gateway)
}

// networkXML is one VM's own NAT network: a /30, so its gateway and the VM are the only addresses
// in it. Its resolver doesn't answer from this machine's /etc/hosts, and refuses names that resolve
// to private addresses, so the guest learns nothing about the network this machine is on.
func networkXML(name, bridge, mac string, id uuid.UUID, subnet netip.Prefix) string {
	gateway, guest := hosts(subnet)
	return fmt.Sprintf(`<network xmlns:dnsmasq='http://libvirt.org/schemas/network/dnsmasq/1.0'>
  <name>%[1]s</name>
  <uuid>%[2]s</uuid>
  <forward mode='nat'/>
  <bridge name='%[3]s' stp='off' delay='0'/>
  <ip address='%[4]s' prefix='%[5]d'>
    <dhcp>
      <range start='%[6]s' end='%[6]s'/>
      <host mac='%[7]s' ip='%[6]s'/>
    </dhcp>
  </ip>
  <dnsmasq:options>
    <dnsmasq:option value='no-hosts'/>
    <dnsmasq:option value='stop-dns-rebind'/>
    <dnsmasq:option value='bogus-priv'/>
    <dnsmasq:option value='domain-needed'/>
    <dnsmasq:option value='quiet-dhcp'/>
  </dnsmasq:options>
</network>
`, text(name), id, text(bridge), gateway, subnet.Bits(), guest, text(mac))
}

// hosts are a /30's two usable addresses: the machine's side and the guest's.
func hosts(subnet netip.Prefix) (gateway, guest netip.Addr) {
	gateway = subnet.Masked().Addr().Next()
	return gateway, gateway.Next()
}

// filterXML is what every guest may send, checked on its interface before the host's IP stack sees
// the frame. $IP and $GATEWAY are each VM's own. Rules run in order of priority; the first that
// matches decides. near are the public networks this machine is on.
func filterXML(name string, id uuid.UUID, near []netip.Prefix) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<filter name='%s' chain='root'>\n  <uuid>%s</uuid>\n", text(name), id)
	// Every match is on Ethernet, ARP, and IP headers (mac, arp, ip), so libvirt checks it on the
	// frame. Its other kinds (tcp, all) become iptables rules, which see only IP, and only on some hosts.
	rule := func(action, direction string, priority int, match string) {
		fmt.Fprintf(&b, "  <rule action='%s' direction='%s' priority='%d'>%s</rule>\n", action, direction, priority, match)
	}
	// Only its own MAC address (libvirt fills in $MAC): this machine remembers every one it sees, so
	// making them up would use up its memory.
	rule("drop", "out", 50, "<mac match='no' srcmacaddr='$MAC'/>")
	// Getting its address, and then renewing it and resolving names, from its own gateway only.
	rule("accept", "out", 100, "<ip srcipaddr='0.0.0.0' dstipaddr='255.255.255.255' protocol='udp' srcportstart='68' dstportstart='67'/>")
	rule("drop", "out", 110, "<ip match='no' srcipaddr='$IP'/>")
	rule("accept", "out", 120, "<ip dstipaddr='$GATEWAY' protocol='udp' srcportstart='68' dstportstart='67'/>")
	rule("accept", "out", 120, "<ip dstipaddr='$GATEWAY' protocol='udp' dstportstart='53'/>")
	rule("accept", "out", 120, "<ip dstipaddr='$GATEWAY' protocol='tcp' dstportstart='53'/>")
	for _, p := range vmguest.Blocked {
		rule("drop", "out", 200, fmt.Sprintf("<ip dstipaddr='%s' dstipmask='%d'/>", p.Addr(), p.Bits()))
	}
	for _, p := range near {
		rule("drop", "out", 210, fmt.Sprintf("<ip dstipaddr='%s' dstipmask='%d'/>", p.Addr(), p.Bits()))
	}
	rule("accept", "inout", 300, "<mac protocolid='ipv4'/>")
	rule("accept", "in", 300, "<mac protocolid='arp'/>")
	rule("accept", "out", 300, "<arp arpsrcmacaddr='$MAC' arpsrcipaddr='$IP'/>")
	rule("drop", "inout", 1000, "") // no match, so every other frame: IPv6, VLANs, and the rest
	b.WriteString("</filter>\n")
	return b.String()
}

func poolXML() string {
	return fmt.Sprintf("<pool type='dir'><name>%s</name><target><path>%s</path><permissions><mode>0711</mode></permissions></target></pool>", poolName, poolPath)
}

// rawVolumeXML is a volume that's filled by an upload of exactly size bytes.
func rawVolumeXML(name string, size int64) string {
	return fmt.Sprintf("<volume><name>%s</name><capacity unit='bytes'>%d</capacity><target><format type='raw'/><permissions><mode>0600</mode></permissions></target></volume>",
		text(name), size)
}

// diskXML is a VM's own disk: an overlay on base, which it never writes to, that can't grow past gib.
func diskXML(name string, gib int, base string) string {
	return fmt.Sprintf("<volume><name>%s</name><capacity unit='GiB'>%d</capacity><allocation>0</allocation>"+
		"<target><format type='qcow2'/><permissions><mode>0600</mode></permissions></target>"+
		"<backingStore><path>%s</path><format type='qcow2'/></backingStore></volume>", text(name), gib, text(base))
}
