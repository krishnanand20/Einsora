package agentidentity

import "github.com/google/uuid"

// EnrollmentRequest has no policy fields. Ownership, name and region come from the token.
type EnrollmentRequest struct {
	// ExpectedMachineID is an optional assertion for renewal, never an authority to choose an ID.
	ExpectedMachineID uuid.UUID `json:"expected_machine_id,omitempty"`
	CSR               []byte    `json:"csr"`
	OS                string    `json:"os"`
	Arch              string    `json:"arch"`
}

type EnrollmentResponse struct {
	MachineID   uuid.UUID `json:"machine_id"`
	Certificate []byte    `json:"certificate"`
	CA          []byte    `json:"ca"`
}

// RenewalRequest asks for a machine's next certificate over its current mutual-TLS connection
// (ADR-0028). It names nothing: the machine is the one the connection's certificate proves.
type RenewalRequest struct {
	CSR []byte `json:"csr"`
}
