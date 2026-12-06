// Package tlsfiles serves HTTPS with a certificate and key from files that the operator, or a tool
// such as certbot, keeps up to date: they're read again when they change, with no restart (ADR-0036).
package tlsfiles

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

const (
	// checkEvery is how often, at most, the files are looked at for a change: on a handshake, so a
	// renewed certificate is served within this long of the next connection after it's written.
	checkEvery = 10 * time.Second
	// expiringSoon is when a certificate's coming expiry is logged as a warning, at each load.
	expiringSoon = 14 * 24 * time.Hour
)

// Certificate is a certificate and key read from files, and read again when they change. A new pair
// that doesn't load (a renewal half written, a key that doesn't match, or a certificate for other
// names) is reported, and the one already loaded is served until the files change again.
type Certificate struct {
	certFile, keyFile string
	mustCover         string // a host name every pair must be good for, or ""
	log               *slog.Logger
	now               func() time.Time

	mu      sync.Mutex
	current *tls.Certificate
	loaded  stamp     // the files when current was read
	failed  stamp     // the files when they last didn't load, so that's reported once
	missing bool      // the files couldn't be looked at, last time: reported once
	checked time.Time // when the files were last looked at
}

// stamp is what's looked at to see that the files changed: their sizes and modification times.
type stamp struct {
	certMod, keyMod   time.Time
	certSize, keySize int64
}

// Load reads the certificate and key, or says why it can't. Unless mustCover is "", the certificate
// must be good for that host name, now and at every renewal. now is the clock (nil: time.Now).
func Load(certFile, keyFile, mustCover string, log *slog.Logger, now func() time.Time) (*Certificate, error) {
	if now == nil {
		now = time.Now
	}
	c := &Certificate{certFile: certFile, keyFile: keyFile, mustCover: mustCover, log: log, now: now}
	st, err := c.stat()
	if err != nil {
		return nil, err
	}
	cert, err := c.read()
	if err != nil {
		return nil, err
	}
	c.current, c.loaded, c.checked = cert, st, now()
	return c, nil
}

func (c *Certificate) stat() (stamp, error) {
	cert, err := os.Stat(c.certFile)
	if err != nil {
		return stamp{}, fmt.Errorf("the certificate file: %w", err)
	}
	key, err := os.Stat(c.keyFile)
	if err != nil {
		return stamp{}, fmt.Errorf("the key file: %w", err)
	}
	return stamp{certMod: cert.ModTime(), keyMod: key.ModTime(), certSize: cert.Size(), keySize: key.Size()}, nil
}

// read loads the pair, checks it's for mustCover, and logs what it holds: the names it's for, and
// when it expires. A key file other users can read is loaded, with a warning.
func (c *Certificate) read() (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return nil, fmt.Errorf("the certificate and key files %s and %s: %w", c.certFile, c.keyFile, err)
	}
	leaf := cert.Leaf
	if leaf == nil {
		if leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
			return nil, fmt.Errorf("the certificate file %s: %w", c.certFile, err)
		}
		cert.Leaf = leaf
	}
	if c.mustCover != "" {
		if err := leaf.VerifyHostname(c.mustCover); err != nil {
			return nil, fmt.Errorf("the certificate in %s is for %v, not %s", c.certFile, leaf.DNSNames, c.mustCover)
		}
	}
	if fi, err := os.Stat(c.keyFile); err == nil && fi.Mode().Perm()&0o077 != 0 {
		c.log.Warn("the TLS key file can be read by other users: make it readable by Einsora's user only (chmod 600)",
			"file", c.keyFile, "mode", fi.Mode().Perm().String())
	}
	attrs := []any{"file", c.certFile, "names", leaf.DNSNames, "expires", leaf.NotAfter.UTC()}
	switch left := leaf.NotAfter.Sub(c.now()); {
	case left <= 0:
		c.log.Error("TLS certificate has expired: browsers will refuse it until it's renewed", attrs...)
	case left < expiringSoon:
		c.log.Warn("TLS certificate expires soon: renew it; the new files are read when they change", attrs...)
	default:
		c.log.Info("TLS certificate loaded", attrs...)
	}
	return &cert, nil
}

// GetCertificate is for tls.Config: the current certificate, read again first if the files changed.
func (c *Certificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if now.Sub(c.checked) < checkEvery {
		return c.current, nil
	}
	c.checked = now
	st, err := c.stat()
	if err != nil {
		if !c.missing {
			c.log.Warn("can't read the TLS files; still serving the certificate already loaded", "err", err)
			c.missing = true
		}
		return c.current, nil
	}
	c.missing = false
	if st == c.loaded || st == c.failed { // unchanged, or the pair already reported
		return c.current, nil
	}
	cert, err := c.read()
	if err != nil {
		c.log.Warn("can't load the changed TLS files; still serving the certificate already loaded, "+
			"and trying again when they change", "err", err)
		c.failed = st
		return c.current, nil
	}
	c.current, c.loaded, c.failed = cert, st, stamp{}
	return c.current, nil
}

// Config is a server's TLS configuration with this certificate: TLS 1.2 or later, and Go's defaults
// otherwise.
func (c *Certificate) Config() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: c.GetCertificate}
}
