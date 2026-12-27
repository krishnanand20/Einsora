package vmguest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestPublicNetworks(t *testing.T) {
	var networks []netip.Prefix
	for _, n := range []string{"203.0.113.9/32", "203.0.113.0/24", "192.168.1.4/32", "192.168.1.0/24", "127.0.0.1/8", "::1/128", "2001:db8::/64",
		"198.51.100.2/32", "203.0.113.0/24", "100.100.1.1/32", "10.8.0.0/16", "0.0.0.0/0"} {
		networks = append(networks, netip.MustParsePrefix(n))
	}
	if got := fmt.Sprint(PublicNetworks(networks)); got != "[203.0.113.0/24 198.51.100.2/32]" {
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

func TestCloudConfig(t *testing.T) {
	key := "ssh-ed25519 AAAA me@laptop\", \"runcmd\": [\"evil\"]"
	raw, err := CloudConfig(key)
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

// The guest gets its one address without asking the network, and nothing by IPv6.
func TestNetworkConfig(t *testing.T) {
	raw, err := NetworkConfig("52:54:00:01:02:03", netip.MustParsePrefix("10.213.0.2/30"), netip.MustParseAddr("10.213.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"version": 2, "ethernets": {"guest": {
		"match": {"macaddress": "52:54:00:01:02:03"}, "addresses": ["10.213.0.2/30"],
		"routes": [{"to": "default", "via": "10.213.0.1"}], "nameservers": {"addresses": ["10.213.0.1"]},
		"dhcp4": false, "dhcp6": false, "accept-ra": false, "link-local": []}}}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %s", raw)
	}
}

// TestSeedISO reads the image back the way the format says to: volume descriptor, root directory,
// files.
func TestSeedISO(t *testing.T) {
	big := strings.Repeat("0123456789abcdef", 300) // more than two sectors
	at := time.Date(2026, 12, 25, 10, 20, 30, 0, time.UTC)
	img, err := SeedISO([]SeedFile{{"user-data", []byte(big)}, {"meta-data", []byte("{}\n")}, {"empty", nil}}, at)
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
		if _, err := SeedISO([]SeedFile{{name, nil}}, at); err == nil {
			t.Errorf("a file named %q was accepted", name)
		}
	}
}

func TestFetchImage(t *testing.T) {
	body := []byte("image content")
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/gone" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	ctx, dir := context.Background(), t.TempDir()
	good := Image{URL: srv.URL + "/ok", SHA256: sha(body)}
	path, err := FetchImage(ctx, srv.Client(), good, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(body) { //nolint:gosec // the test's own file
		t.Errorf("got %q", got)
	}
	if _, err := FetchImage(ctx, srv.Client(), good, dir); err != nil || hits != 1 {
		t.Errorf("a file already there, and right, was downloaded again (%d requests, %v)", hits, err)
	}
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := FetchImage(ctx, srv.Client(), good, dir); err != nil || hits != 2 {
		t.Errorf("a damaged file is fetched again (%d requests, %v)", hits, err)
	}
	for _, bad := range []Image{{URL: srv.URL + "/ok", SHA256: sha([]byte("another"))}, {URL: srv.URL + "/gone", SHA256: sha([]byte("x"))}} {
		if path, err := FetchImage(ctx, srv.Client(), bad, dir); err == nil {
			t.Errorf("%s was accepted as %s", bad.URL, path)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".download-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// Every gateway found here is a single IPv4 address, whatever this machine's routing table holds.
func TestMachineAddresses(t *testing.T) {
	got, err := MachineAddresses()
	if err != nil {
		t.Fatal(err)
	}
	loopback := false
	for _, p := range got {
		if !p.Addr().Is4() || p.Addr().IsUnspecified() {
			t.Errorf("%s isn't an IPv4 address or network", p)
		}
		loopback = loopback || p.String() == "127.0.0.1/32"
	}
	if !loopback {
		t.Errorf("no 127.0.0.1 in %v", got)
	}
}
