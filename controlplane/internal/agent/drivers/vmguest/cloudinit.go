package vmguest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"

	"github.com/google/uuid"
)

// The guest serves sshd on vsock itself: Ubuntu 24.04's systemd doesn't do so on its own yet.
const (
	sshSocketUnit = `[Unit]
Description=SSH from the machine this VM runs on (Einsora)

[Socket]
ListenStream=vsock::22
Accept=yes
MaxConnections=64

[Install]
WantedBy=sockets.target
`
	sshServiceUnit = `[Unit]
Description=SSH session from the machine this VM runs on (Einsora)
After=ssh.service

[Service]
ExecStart=-/usr/sbin/sshd -i
StandardInput=socket
KillMode=process
RuntimeDirectory=sshd
RuntimeDirectoryMode=0755
RuntimeDirectoryPreserve=yes
`
)

// CloudConfig is the guest's first-boot setup, written as JSON (valid YAML), so no input can break
// out of its field.
func CloudConfig(sshKey string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"ssh_authorized_keys": []string{sshKey},
		"ssh_pwauth":          false,
		"disable_root":        true,
		"manage_etc_hosts":    "localhost", // it knows its own name without asking anyone: sudo looks it up
		"write_files": []any{
			map[string]any{"path": "/etc/systemd/system/einsora-ssh.socket", "permissions": "0644", "content": sshSocketUnit},
			map[string]any{"path": "/etc/systemd/system/einsora-ssh@.service", "permissions": "0644", "content": sshServiceUnit},
		},
		"runcmd": []any{
			[]string{"systemctl", "daemon-reload"},
			[]string{"systemctl", "enable", "--now", "einsora-ssh.socket"},
		},
	})
	return "#cloud-config\n" + string(body) + "\n", err
}

// MetaData names the VM to cloud-init. The instance ID never changes, so first-boot setup runs once,
// however often the VM starts, and its SSH host keys stay the same.
func MetaData(id uuid.UUID) (string, error) {
	body, err := json.Marshal(map[string]string{"instance-id": id.String(), "local-hostname": "vm-" + id.String()[:8]})
	return string(body) + "\n", err
}

// NetworkConfig gives the guest its one address, for a network that has no DHCP server, and no IPv6.
func NetworkConfig(mac string, address netip.Prefix, gateway netip.Addr) (string, error) {
	body, err := json.Marshal(map[string]any{
		"version": 2,
		"ethernets": map[string]any{"guest": map[string]any{
			"match":       map[string]string{"macaddress": mac},
			"addresses":   []string{address.String()},
			"routes":      []any{map[string]string{"to": "default", "via": gateway.String()}},
			"nameservers": map[string]any{"addresses": []string{gateway.String()}},
			"dhcp4":       false,
			"dhcp6":       false,
			"accept-ra":   false,
			"link-local":  []string{},
		}},
	})
	return string(body) + "\n", err
}

// MAC is the VM's Ethernet address: always the same, so its guest finds the same interface every time.
func MAC(id uuid.UUID) string {
	sum := sha256.Sum256(id[:])
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", sum[0], sum[1], sum[2])
}
