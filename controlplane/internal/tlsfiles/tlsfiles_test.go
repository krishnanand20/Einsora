package tlsfiles_test

import (
	"bytes"
	"crypto/tls"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
	"github.com/krishnanand20/einsora/controlplane/internal/tlsfiles"
)

// logs is a log that tests read back.
type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logs) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// served is the certificate a handshake now gets: its first name.
func served(t *testing.T, c *tlsfiles.Certificate) string {
	t.Helper()
	cert, err := c.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	return cert.Leaf.DNSNames[0]
}

// replace writes a new certificate for names over certFile and keyFile, as a renewal would, with a
// modification time of at, so a change is seen whatever the file system's time resolution.
func replace(t *testing.T, certFile, keyFile string, at time.Time, names ...string) {
	t.Helper()
	dir := t.TempDir()
	newCert, newKey, _ := testutil.WriteServerCert(t, dir, "new", at.Add(90*24*time.Hour), names...)
	for from, to := range map[string]string{newCert: certFile, newKey: keyFile} {
		if to == "" {
			continue
		}
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(to, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// A certificate must be good for the host it's loaded for: a workload's, under a wildcard.
func TestLoadChecksTheNameItMustCover(t *testing.T) {
	var l logs
	certFile, keyFile, _ := testutil.WriteServerCert(t, t.TempDir(), "ws", time.Now().Add(90*24*time.Hour), "*.ws.example.test", "ws.example.test")
	c, err := tlsfiles.Load(certFile, keyFile, "w-0b0c0d0e-0000-4000-8000-000000000001.ws.example.test", l.logger(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(l.String(), "TLS certificate loaded") || !strings.Contains(l.String(), "*.ws.example.test") {
		t.Errorf("log = %s; want the certificate's names", l.String())
	}
	if cfg := c.Config(); cfg.MinVersion != tls.VersionTLS12 || cfg.GetCertificate == nil {
		t.Errorf("config = %+v", cfg)
	}
	for _, host := range []string{"ws2.example.test", "a.b.ws.example.test", "example.test"} {
		if _, err := tlsfiles.Load(certFile, keyFile, host, slog.New(slog.DiscardHandler), nil); err == nil || !strings.Contains(err.Error(), "not "+host) {
			t.Errorf("%s: %v; want not covered", host, err)
		}
	}
}

// A key file other users can read still loads, with a warning saying how to fix it.
func TestReadableKeyIsReported(t *testing.T) {
	var l logs
	certFile, keyFile, _ := testutil.WriteServerCert(t, t.TempDir(), "ws", time.Now().Add(90*24*time.Hour), "ws.example.test")
	if err := os.Chmod(keyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tlsfiles.Load(certFile, keyFile, "", l.logger(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(l.String(), "can be read by other users") {
		t.Errorf("log = %s; want a warning about the key file", l.String())
	}
}

func TestLoadRefusesWhatItCantServe(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, _ := testutil.WriteServerCert(t, dir, "a", time.Now().Add(time.Hour), "a.example.test")
	_, otherKey, _ := testutil.WriteServerCert(t, dir, "b", time.Now().Add(time.Hour), "b.example.test")
	garbage := filepath.Join(dir, "garbage.pem")
	if err := os.WriteFile(garbage, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, files := range map[string][2]string{
		"no certificate file": {filepath.Join(dir, "missing.crt"), keyFile},
		"no key file":         {certFile, filepath.Join(dir, "missing.key")},
		"another's key":       {certFile, otherKey},
		"not PEM":             {garbage, keyFile},
	} {
		if _, err := tlsfiles.Load(files[0], files[1], "", slog.New(slog.DiscardHandler), nil); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// A certificate near or past its expiry is logged loudly, each time it's loaded.
func TestExpiryIsLogged(t *testing.T) {
	for name, tc := range map[string]struct {
		left time.Duration
		want string
	}{
		"in 3 days": {3 * 24 * time.Hour, "level=WARN msg=\"TLS certificate expires soon"},
		"expired":   {-time.Hour, "level=ERROR msg=\"TLS certificate has expired"},
	} {
		t.Run(name, func(t *testing.T) {
			var l logs
			certFile, keyFile, _ := testutil.WriteServerCert(t, t.TempDir(), "ws", time.Now().Add(tc.left), "ws.example.test")
			if _, err := tlsfiles.Load(certFile, keyFile, "", l.logger(), nil); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(l.String(), tc.want) {
				t.Errorf("log = %s; want %s", l.String(), tc.want)
			}
		})
	}
}

// Renewed files are served from the first handshake after the next check, with no restart.
func TestReadsChangedFiles(t *testing.T) {
	clock := testutil.NewClock(time.Now())
	certFile, keyFile, _ := testutil.WriteServerCert(t, t.TempDir(), "ws", clock.Now().Add(90*24*time.Hour), "old.example.test")
	c, err := tlsfiles.Load(certFile, keyFile, "", slog.New(slog.DiscardHandler), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	replace(t, certFile, keyFile, clock.Now().Add(time.Minute), "new.example.test")
	if got := served(t, c); got != "old.example.test" {
		t.Errorf("before the next check: %s; want the old one still", got)
	}
	clock.Advance(11 * time.Second)
	if got := served(t, c); got != "new.example.test" {
		t.Errorf("after the next check: %s; want the renewed one", got)
	}
}

// A renewal caught half written (a new certificate, the old key), or files that vanish for a moment,
// don't stop HTTPS: the certificate already loaded is served, it's reported once, and the pair loads
// once the files are whole again.
func TestKeepsServingWhenNewFilesDontLoad(t *testing.T) {
	var l logs
	clock := testutil.NewClock(time.Now())
	certFile, keyFile, _ := testutil.WriteServerCert(t, t.TempDir(), "ws", clock.Now().Add(90*24*time.Hour), "old.example.test")
	c, err := tlsfiles.Load(certFile, keyFile, "", l.logger(), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	replace(t, certFile, "", clock.Now().Add(time.Minute), "new.example.test") // the certificate only
	for range 3 {
		clock.Advance(11 * time.Second)
		if got := served(t, c); got != "old.example.test" {
			t.Fatalf("half renewed: %s; want the old one still", got)
		}
	}
	if n := strings.Count(l.String(), "can't load the changed TLS files"); n != 1 {
		t.Errorf("reported %d times; want once:\n%s", n, l.String())
	}

	replace(t, certFile, keyFile, clock.Now().Add(2*time.Minute), "new.example.test")
	clock.Advance(11 * time.Second)
	if got := served(t, c); got != "new.example.test" {
		t.Errorf("once whole: %s; want the renewed one", got)
	}

	if err := os.Remove(keyFile); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		clock.Advance(11 * time.Second)
		if got := served(t, c); got != "new.example.test" {
			t.Fatalf("with the key gone: %s; want the loaded one still", got)
		}
	}
	if n := strings.Count(l.String(), "can't read the TLS files"); n != 1 {
		t.Errorf("a missing file reported %d times; want once:\n%s", n, l.String())
	}
}

// A renewal for other names (the wrong certificate copied into place) isn't served: every workload's
// host would fail its handshake. The certificate already loaded stays, it's reported once, and the
// right one is served once it's there.
func TestKeepsServingWhenRenewedForOtherNames(t *testing.T) {
	var l logs
	clock := testutil.NewClock(time.Now())
	certFile, keyFile, _ := testutil.WriteServerCert(t, t.TempDir(), "ws", clock.Now().Add(90*24*time.Hour), "*.ws.example.test")
	c, err := tlsfiles.Load(certFile, keyFile, "w-1.ws.example.test", l.logger(), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	replace(t, certFile, keyFile, clock.Now().Add(time.Minute), "*.other.test")
	for range 3 {
		clock.Advance(11 * time.Second)
		if got := served(t, c); got != "*.ws.example.test" {
			t.Fatalf("renewed for other names: %s; want the loaded one still", got)
		}
	}
	if n := strings.Count(l.String(), "not w-1.ws.example.test"); n != 1 {
		t.Errorf("reported %d times; want once:\n%s", n, l.String())
	}
	replace(t, certFile, keyFile, clock.Now().Add(2*time.Minute), "*.ws.example.test", "renewed.ws.example.test")
	clock.Advance(11 * time.Second)
	if cert, _ := c.GetCertificate(&tls.ClientHelloInfo{}); len(cert.Leaf.DNSNames) != 2 {
		t.Errorf("once the right one is there: %v; want it served", cert.Leaf.DNSNames)
	}
}
