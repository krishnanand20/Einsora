package agentidentity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"math/big"
	"net"
	"net/url"
	"time"

	"github.com/google/uuid"
)

// Authority is private control-plane state. Marshal it only to an owner-only file.
type Authority struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

func New(now time.Time) (*Authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := serialNumber()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "Einsora agent CA"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(10, 0, 0), IsCA: true, BasicConstraintsValid: true,
		MaxPathLen: 0, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &Authority{certificate: cert, key: key}, nil
}

func Parse(certificate, privateKey []byte, now time.Time) (*Authority, error) {
	cert, err := x509.ParseCertificate(certificate)
	if err != nil {
		return nil, errors.New("invalid saved agent CA certificate")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, errors.New("invalid saved agent CA key")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("agent CA needs a P-256 key")
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) || !cert.IsCA || !cert.BasicConstraintsValid ||
		cert.CheckSignatureFrom(cert) != nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, errors.New("saved agent CA is invalid, expired, or does not match its key")
	}
	return &Authority{certificate: cert, key: key}, nil
}

func (a *Authority) Marshal() (certificate, privateKey []byte, err error) {
	key, err := x509.MarshalPKCS8PrivateKey(a.key)
	return a.Certificate(), key, err
}

func (a *Authority) Certificate() []byte { return append([]byte(nil), a.certificate.Raw...) }
func Fingerprint(der []byte) string      { sum := sha256.Sum256(der); return hex.EncodeToString(sum[:]) }

// Issue ignores the CSR's subject and SANs. Only the registered machine ID is signed.
func (a *Authority) Issue(id uuid.UUID, csr []byte, now time.Time) ([]byte, error) {
	if id == uuid.Nil {
		return nil, errors.New("missing machine identity")
	}
	request, err := CheckCSR(csr)
	if err != nil {
		return nil, err
	}
	template, err := a.leaf(now, 30*24*time.Hour)
	if err != nil {
		return nil, err
	}
	template.URIs = []*url.URL{IdentityURI(id)}
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	return x509.CreateCertificate(rand.Reader, template, a.certificate, request.PublicKey, a.key)
}

func CheckCSR(der []byte) (*x509.CertificateRequest, error) {
	if len(der) == 0 || len(der) > 8192 {
		return nil, errors.New("invalid agent certificate request")
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil || csr.CheckSignature() != nil {
		return nil, errors.New("invalid agent certificate request signature")
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("agent certificate request needs a P-256 key")
	}
	return csr, nil
}

func (a *Authority) ServerCertificate(host string, now time.Time) (tls.Certificate, error) {
	if host == "" {
		return tls.Certificate{}, errors.New("missing agent server hostname")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template, err := a.leaf(now, 7*24*time.Hour)
	if err != nil {
		return tls.Certificate{}, err
	}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err := x509.CreateCertificate(rand.Reader, template, a.certificate, &key.PublicKey, a.key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der, a.Certificate()}, PrivateKey: key}, nil
}

func (a *Authority) leaf(now time.Time, lifetime time.Duration) (*x509.Certificate, error) {
	if now.Before(a.certificate.NotBefore) || !now.Add(time.Hour).Before(a.certificate.NotAfter) {
		return nil, errors.New("agent CA is not valid long enough to issue certificates")
	}
	serial, err := serialNumber()
	if err != nil {
		return nil, err
	}
	notAfter := now.Add(lifetime)
	if notAfter.After(a.certificate.NotAfter) {
		notAfter = a.certificate.NotAfter
	}
	return &x509.Certificate{SerialNumber: serial, NotBefore: now.Add(-time.Minute), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}, nil
}

func serialNumber() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
}

// Origin permits one HTTPS authority only; tokens never enter URLs or redirects.
func Origin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" || u.RawPath != "" || (u.Path != "" && u.Path != "/") || u.Opaque != "" {
		return nil, errors.New("agent server must be an HTTPS origin without credentials, path, query, or fragment")
	}
	u.Path = ""
	return u, nil
}
