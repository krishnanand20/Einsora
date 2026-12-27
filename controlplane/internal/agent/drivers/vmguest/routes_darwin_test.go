package vmguest

import (
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"testing"
)

// What's read from the kernel has the router that macOS's own tool names.
func TestRouters(t *testing.T) {
	out, err := exec.Command("/sbin/route", "-n", "get", "default").CombinedOutput()
	gateway := regexp.MustCompile(`gateway: ([0-9.]+)\n`).FindSubmatch(out)
	if err != nil || gateway == nil {
		t.Skipf("this Mac has no IPv4 router now: %s", out)
	}
	got, err := routers()
	if err != nil {
		t.Fatal(err)
	}
	if want := netip.PrefixFrom(netip.MustParseAddr(string(gateway[1])), 32); !slices.Contains(got, want) {
		t.Errorf("its router %s isn't among %v", want, got)
	}
}
