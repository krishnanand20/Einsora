// Package agentidentity defines machine certificate identities and issuance. It owns no runtime or store.
package agentidentity

import (
	"crypto/x509"
	"errors"
	"net/url"

	"github.com/google/uuid"
)

// IdentityURI is the sole machine identity permitted in an agent certificate's URI SAN.
func IdentityURI(id uuid.UUID) *url.URL {
	return &url.URL{Scheme: "spiffe", Host: "einsora.dev", Path: "/machine/" + id.String()}
}

// MachineID never accepts a common name, request header, or a machine ID in a request body.
func MachineID(cert *x509.Certificate) (uuid.UUID, error) {
	if cert == nil || len(cert.URIs) != 1 {
		return uuid.Nil, errors.New("agent certificate needs one machine URI")
	}
	uri := cert.URIs[0]
	if uri == nil || uri.Scheme != "spiffe" || uri.Host != "einsora.dev" || uri.User != nil || uri.RawQuery != "" || uri.Fragment != "" || uri.RawPath != "" || uri.Opaque != "" || uri.ForceQuery {
		return uuid.Nil, errors.New("invalid agent certificate identity")
	}
	const prefix = "/machine/"
	if len(uri.Path) != len(prefix)+36 || uri.Path[:len(prefix)] != prefix {
		return uuid.Nil, errors.New("invalid agent machine URI")
	}
	id, err := uuid.Parse(uri.Path[len(prefix):])
	if err != nil || id == uuid.Nil || uri.String() != IdentityURI(id).String() {
		return uuid.Nil, errors.New("invalid agent machine identity")
	}
	return id, nil
}
