package agentidentity

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// Credentials is a single private, atomic envelope. Pending credentials keep their key before
// enrollment starts, making a lost response recoverable. It never contains the enrollment token.
type Credentials struct {
	Version    int    `json:"version"`
	ServerURL  string `json:"server_url"`
	CASHA256   string `json:"ca_sha256"`
	PrivateKey []byte `json:"private_key"`
	// A renewal saves its next key before sending the CSR without replacing working credentials.
	PendingKey  []byte    `json:"pending_key,omitempty"`
	MachineID   uuid.UUID `json:"machine_id"`
	Certificate []byte    `json:"certificate,omitempty"`
	CA          []byte    `json:"ca,omitempty"`
}

func Pending(serverURL, pin string) (Credentials, error) {
	u, err := Origin(serverURL)
	if err != nil {
		return Credentials{}, err
	}
	decoded, err := hex.DecodeString(pin)
	if err != nil || len(decoded) != 32 {
		return Credentials{}, errors.New("ca-sha256 must contain 64 hexadecimal characters")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Credentials{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return Credentials{}, err
	}
	return Credentials{Version: 1, ServerURL: u.String(), CASHA256: hex.EncodeToString(decoded), PrivateKey: der}, nil
}

func (c Credentials) key() (*ecdsa.PrivateKey, error) {
	if c.Version != 1 {
		return nil, errors.New("unsupported agent identity version")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		return nil, errors.New("invalid saved agent key")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("saved agent identity needs a P-256 key")
	}
	return key, nil
}

// TLS validates every part of the persisted identity before it can reconnect.
func (c Credentials) TLS(now time.Time) (*tls.Config, error) {
	u, err := Origin(c.ServerURL)
	if err != nil {
		return nil, err
	}
	key, err := c.key()
	if err != nil {
		return nil, err
	}
	root, err := x509.ParseCertificate(c.CA)
	if err != nil || Fingerprint(c.CA) != c.CASHA256 || !root.IsCA || root.CheckSignatureFrom(root) != nil {
		return nil, errors.New("saved agent CA does not match the pinned authority")
	}
	leaf, err := x509.ParseCertificate(c.Certificate)
	if err != nil {
		return nil, errors.New("invalid saved agent certificate")
	}
	id, err := MachineID(leaf)
	if err != nil || id != c.MachineID {
		return nil, errors.New("saved certificate does not match this machine")
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("saved agent key does not match its certificate")
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	if _, err = leaf.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, errors.New("agent certificate is invalid or expired; reenrollment is required")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ServerName: u.Hostname(), Certificates: []tls.Certificate{{Certificate: [][]byte{c.Certificate}, PrivateKey: key}}}, nil
}

// Enroll verifies a pinned CA and hostname during the TLS handshake, before any token is sent.
func (c Credentials) Enroll(ctx context.Context, token, osName, arch string, now func() time.Time) (Credentials, error) {
	if now == nil {
		now = time.Now
	}
	if len(c.Certificate) != 0 || len(c.CA) != 0 {
		return Credentials{}, errors.New("agent identity is already enrolled")
	}
	u, err := Origin(c.ServerURL)
	if err != nil {
		return Credentials{}, err
	}
	decoded, err := hex.DecodeString(c.CASHA256)
	if err != nil || len(decoded) != 32 {
		return Credentials{}, errors.New("invalid CA fingerprint")
	}
	key, err := c.key()
	if err != nil {
		return Credentials{}, err
	}
	if len(token) != 47 {
		return Credentials{}, errors.New("EINSORA_ENROLLMENT_TOKEN is required for first enrollment")
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return Credentials{}, err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: u.Hostname(), InsecureSkipVerify: true, //nolint:gosec // VerifyConnection below verifies the pinned CA, chain, hostname and dates before HTTP
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) < 2 {
				return errors.New("agent server did not supply the pinned CA")
			}
			root := state.PeerCertificates[len(state.PeerCertificates)-1]
			if Fingerprint(root.Raw) != c.CASHA256 || !root.IsCA || root.CheckSignatureFrom(root) != nil {
				return errors.New("agent server CA does not match ca-sha256")
			}
			roots := x509.NewCertPool()
			roots.AddCert(root)
			intermediates := x509.NewCertPool()
			for _, cert := range state.PeerCertificates[1 : len(state.PeerCertificates)-1] {
				intermediates.AddCert(cert)
			}
			_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: u.Hostname(), CurrentTime: now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
			return err
		}}
	tr := &http.Transport{TLSClientConfig: tlsConfig, Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, ResponseHeaderTimeout: 10 * time.Second, MaxResponseHeaderBytes: 16 << 10, DisableCompression: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	body, err := json.Marshal(EnrollmentRequest{ExpectedMachineID: c.MachineID, CSR: csr, OS: osName, Arch: arch})
	if err != nil {
		return Credentials{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String()+"/agent/v1/enroll", bytes.NewReader(body))
	if err != nil {
		return Credentials{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Credentials{}, fmt.Errorf("enroll agent: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		return Credentials{}, fmt.Errorf("agent enrollment refused (HTTP %d)", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if err != nil {
		return Credentials{}, err
	}
	if len(raw) > 64<<10 {
		return Credentials{}, errors.New("agent enrollment response is too large")
	}
	var out EnrollmentResponse
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&out); err != nil {
		return Credentials{}, errors.New("invalid agent enrollment response")
	}
	if err = decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return Credentials{}, errors.New("invalid trailing enrollment response")
	}
	if c.MachineID != uuid.Nil && c.MachineID != out.MachineID {
		return Credentials{}, errors.New("enrollment token belongs to a different machine")
	}
	c.MachineID, c.Certificate, c.CA = out.MachineID, out.Certificate, out.CA
	if _, err = c.TLS(now()); err != nil {
		return Credentials{}, err
	}
	return c, nil
}
