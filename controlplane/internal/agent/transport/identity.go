// Package transport carries agent Sync and Output over HTTPS with mutual TLS (ADR-0016).
// It owns no business state. Its caller must authorize the verified certificate against current
// machine registration, region, and revocation state on every request.
package transport

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/url"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
)

// IdentityURI is the canonical machine URI SAN.
func IdentityURI(id uuid.UUID) *url.URL { return agentidentity.IdentityURI(id) }

// MachineID extracts only a canonical machine URI SAN.
func MachineID(cert *x509.Certificate) (uuid.UUID, error) { return agentidentity.MachineID(cert) }

// ServerTLS configures verification by the dedicated agent CA. Registration and revocation still
// belong to the handler's Authorize callback, including on connections established before revoke.
func ServerTLS(server tls.Certificate, clientCAs *x509.CertPool) (*tls.Config, error) {
	if len(server.Certificate) == 0 || server.PrivateKey == nil || clientCAs == nil {
		return nil, errors.New("agent HTTPS server needs a server certificate and client CA")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{server}, ClientCAs: clientCAs, ClientAuth: tls.RequireAndVerifyClientCert}, nil
}
