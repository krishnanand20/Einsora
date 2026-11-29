package service

import (
	"context"
	"crypto/x509"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

const AgentEnrollmentTTL = 15 * time.Minute
const AgentEnrollmentPrefix = "eet_"

type enrollmentConfig struct {
	ca     *agentidentity.Authority
	url    string
	region domain.Region
}

// WithAgentEnrollment is startup wiring: the API issues tokens, never runtime instructions.
func (s *Service) WithAgentEnrollment(ca *agentidentity.Authority, endpoint string, region domain.Region) (*Service, error) {
	u, err := agentidentity.Origin(endpoint)
	if err != nil || ca == nil || !region.Valid() {
		return nil, errors.New("invalid regional enrollment configuration")
	}
	s.enrollment = &enrollmentConfig{ca: ca, url: u.String(), region: region}
	return s, nil
}

type CreateAgentEnrollmentInput struct {
	MachineID uuid.UUID     `json:"machine_id,omitempty"`
	Name      string        `json:"name"`
	Region    domain.Region `json:"region"`
	Password  string        `json:"password,omitempty"`
}

type CreatedAgentEnrollment struct {
	Enrollment                 domain.AgentEnrollment
	Token, ServerURL, CASHA256 string
}

// AgentEnrollmentSettings describes this API's regional listener without exposing private state.
func (s *Service) AgentEnrollmentSettings() (enabled bool, region domain.Region) {
	if s.enrollment == nil {
		return false, ""
	}
	return true, s.enrollment.region
}

func (s *Service) CreateAgentEnrollment(ctx context.Context, p domain.Principal, in CreateAgentEnrollmentInput, client string) (CreatedAgentEnrollment, error) {
	// A machine in a team hosts its members' workloads, and whoever runs it can see them (ADR-0029):
	// only the team's admins add or replace one.
	if err := requireTeamAdmin(p); err != nil {
		return CreatedAgentEnrollment{}, err
	}
	if p.Via != domain.AuthDev {
		if _, err := s.checkPassword(ctx, p, in.Password, client); err != nil {
			return CreatedAgentEnrollment{}, err
		}
	}
	return s.createAgentEnrollment(ctx, p, in)
}

// CreateAgentEnrollmentLocal is an operator action, like SetupOwner: its caller must have
// access to the private database and CA. It is never called by a public request handler.
func (s *Service) CreateAgentEnrollmentLocal(ctx context.Context, tenant string, in CreateAgentEnrollmentInput) (CreatedAgentEnrollment, error) {
	return s.createAgentEnrollment(ctx, domain.Principal{TenantSlug: tenant, Subject: "local operator"}, in)
}

func (s *Service) createAgentEnrollment(ctx context.Context, p domain.Principal, in CreateAgentEnrollmentInput) (CreatedAgentEnrollment, error) {
	if s.enrollment == nil {
		return CreatedAgentEnrollment{}, domain.Errorf(domain.CodeInvalid, "network agent enrollment is not enabled")
	}
	if in.MachineID == uuid.Nil && !domain.ValidSlug(in.Name) {
		return CreatedAgentEnrollment{}, domain.Errorf(domain.CodeInvalid, "machine name must be 1-40 lowercase letters, digits, or '-'")
	}
	region := in.Region
	if region == "" {
		region = s.enrollment.region
	}
	if region != s.enrollment.region {
		return CreatedAgentEnrollment{}, domain.Errorf(domain.CodeInvalid, "enrollment must use this listener's region")
	}
	if _, ok := s.catalog.Region(region); !ok {
		return CreatedAgentEnrollment{}, domain.Errorf(domain.CodeInvalid, "unknown region")
	}
	token, hash, err := credential.NewToken(AgentEnrollmentPrefix)
	if err != nil {
		return CreatedAgentEnrollment{}, err
	}
	var e domain.AgentEnrollment
	err = s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		now := s.now().UTC()
		e = domain.AgentEnrollment{ID: uuid.Must(uuid.NewV7()), TenantID: t.ID, MachineID: uuid.Must(uuid.NewV7()), Name: in.Name, Region: region, TokenHash: hash, CreatedAt: now, ExpiresAt: now.Add(AgentEnrollmentTTL)}
		if in.MachineID != uuid.Nil {
			m, err := q.GetMachine(ctx, t.ID, in.MachineID)
			if err != nil {
				return err
			}
			if m.Region != region {
				return domain.Errorf(domain.CodeInvalid, "renewal cannot change the machine's region")
			}
			c, err := q.AgentCertificate(ctx, t.ID, m.ID)
			if err != nil {
				return err
			}
			if in.Name != "" && in.Name != m.Name {
				return domain.Errorf(domain.CodeInvalid, "renewal cannot change the machine's name")
			}
			e.MachineID, e.Name, e.ExpectedFingerprint = m.ID, m.Name, c.Fingerprint
			return q.CreateAgentEnrollment(ctx, e)
		}
		machines, err := q.ListMachines(ctx, t.ID)
		if err != nil {
			return err
		}
		for _, m := range machines {
			if m.Name == in.Name {
				return domain.Errorf(domain.CodeConflict, "machine name already exists")
			}
		}
		return q.CreateAgentEnrollment(ctx, e)
	})
	if err != nil {
		return CreatedAgentEnrollment{}, err
	}
	return CreatedAgentEnrollment{Enrollment: e, Token: token, ServerURL: s.enrollment.url, CASHA256: agentidentity.Fingerprint(s.enrollment.ca.Certificate())}, nil
}

func (s *Service) ListAgentEnrollments(ctx context.Context, p domain.Principal) ([]domain.AgentEnrollment, error) {
	if err := requireTeamAdmin(p); err != nil {
		return nil, err
	}
	var out []domain.AgentEnrollment
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		var err error
		out, err = q.ListAgentEnrollments(ctx, t.ID)
		return err
	})
	return out, err
}

func (s *Service) RevokeAgentEnrollment(ctx context.Context, p domain.Principal, id uuid.UUID) error {
	if err := requireTeamAdmin(p); err != nil {
		return err
	}
	return s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		return q.RevokeAgentEnrollment(ctx, t.ID, id, s.now().UTC())
	})
}

func (s *Service) RevokeAgentCertificate(ctx context.Context, p domain.Principal, id uuid.UUID) error {
	if err := requireTeamAdmin(p); err != nil {
		return err
	}
	return s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		return q.RevokeAgentCertificate(ctx, t.ID, id, s.now().UTC())
	})
}

// EnrollAgent consumes a bootstrap credential atomically with registration and issuance.
// A retry must prove possession of the original key and never mints a second certificate.
func (s *Service) EnrollAgent(ctx context.Context, token string, in agentidentity.EnrollmentRequest) (agentidentity.EnrollmentResponse, error) {
	denied := domain.Errorf(domain.CodeUnauthenticated, "agent enrollment was refused")
	if s.enrollment == nil || len(token) != len(AgentEnrollmentPrefix)+43 {
		return agentidentity.EnrollmentResponse{}, denied
	}
	csr, err := agentidentity.CheckCSR(in.CSR)
	if err != nil {
		return agentidentity.EnrollmentResponse{}, domain.Errorf(domain.CodeInvalid, "invalid agent certificate request")
	}
	keyHash := agentidentity.Fingerprint(csr.RawSubjectPublicKeyInfo)
	var out agentidentity.EnrollmentResponse
	err = s.store.InTx(ctx, func(q store.Queries) error {
		e, err := q.AgentEnrollmentByHash(ctx, credential.HashToken(token))
		if domain.IsNotFound(err) {
			return denied
		}
		if err != nil {
			return err
		}
		now := s.now().UTC()
		if e.Region != s.enrollment.region || !e.RevokedAt.IsZero() || !now.Before(e.ExpiresAt) || in.ExpectedMachineID != uuid.Nil && in.ExpectedMachineID != e.MachineID {
			return denied
		}
		m := domain.Machine{ID: e.MachineID, TenantID: e.TenantID, Name: e.Name, Region: e.Region, OS: in.OS, Arch: in.Arch, Sharing: domain.SharingPrivate, CreatedAt: now}
		if err := m.Validate(); err != nil {
			return domain.Errorf(domain.CodeInvalid, "unsupported machine platform")
		}
		var cert domain.AgentCertificate
		if !e.UsedAt.IsZero() {
			if e.PublicKeyHash != keyHash {
				return denied
			}
			cert, err = q.AgentCertificate(ctx, e.TenantID, e.MachineID)
			if err != nil {
				return err
			}
			if !cert.ValidAt(now) {
				return denied
			}
			parsed, err := x509.ParseCertificate(cert.Certificate)
			if err != nil {
				return err
			}
			if agentidentity.Fingerprint(parsed.RawSubjectPublicKeyInfo) != keyHash {
				return denied
			}
		} else {
			der, err := s.enrollment.ca.Issue(e.MachineID, in.CSR, now)
			if err != nil {
				return err
			}
			parsed, err := x509.ParseCertificate(der)
			if err != nil {
				return err
			}
			cert = domain.AgentCertificate{MachineID: e.MachineID, TenantID: e.TenantID, Fingerprint: agentidentity.Fingerprint(der), Certificate: der, NotBefore: parsed.NotBefore, NotAfter: parsed.NotAfter}
			if e.ExpectedFingerprint == "" {
				if err = q.CreateMachine(ctx, m); err != nil {
					return err
				}
				if err = q.CreateAgentCertificate(ctx, cert); err != nil {
					return err
				}
			} else {
				existing, err := q.GetMachine(ctx, e.TenantID, e.MachineID)
				if err != nil {
					return err
				}
				if existing.OS != in.OS || existing.Arch != in.Arch || existing.Region != e.Region {
					return denied
				}
				if err = q.ReplaceAgentCertificate(ctx, cert, e.ExpectedFingerprint); err != nil {
					return err
				}
			}
			if err = q.UseAgentEnrollment(ctx, e.TenantID, e.ID, keyHash, now); err != nil {
				return err
			}
		}
		out = agentidentity.EnrollmentResponse{MachineID: e.MachineID, Certificate: cert.Certificate, CA: s.enrollment.ca.Certificate()}
		return nil
	})
	return out, err
}

// AuthorizeAgent binds a verified leaf to its current registration and regional credential.
// Transport calls it before dispatch and again before returning a long-poll response.
func (s *Service) AuthorizeAgent(ctx context.Context, id uuid.UUID, leaf *x509.Certificate) error {
	if s.enrollment == nil || leaf == nil {
		return domain.Errorf(domain.CodeUnauthenticated, "agent is not authorized")
	}
	return s.store.InTx(ctx, func(q store.Queries) error {
		cert, err := q.AgentCertificateByFingerprint(ctx, agentidentity.Fingerprint(leaf.Raw))
		if err != nil {
			return err
		}
		if cert.MachineID != id || !cert.ValidAt(s.now()) {
			return domain.Errorf(domain.CodeUnauthenticated, "agent is not authorized")
		}
		m, err := q.GetMachine(ctx, cert.TenantID, id)
		if err != nil {
			return err
		}
		if m.Region != s.enrollment.region {
			return domain.Errorf(domain.CodeUnauthenticated, "agent is not authorized in this region")
		}
		return nil
	})
}

// RenewAgentCertificate issues machine id's next certificate, asked for over a connection that
// proved leaf (ADR-0028). Only the machine's current certificate, unrevoked, in this region, and
// past half its life renews, and only for a new key: the old certificate stops working at once.
// The certificate it replaced may ask again, for the same key, when the answer was lost; that
// returns the certificate already issued and issues nothing.
func (s *Service) RenewAgentCertificate(ctx context.Context, id uuid.UUID, leaf *x509.Certificate, in agentidentity.RenewalRequest) (agentidentity.EnrollmentResponse, error) {
	denied := domain.Errorf(domain.CodeUnauthenticated, "agent certificate renewal was refused")
	if s.enrollment == nil || leaf == nil {
		return agentidentity.EnrollmentResponse{}, denied
	}
	csr, err := agentidentity.CheckCSR(in.CSR)
	if err != nil {
		return agentidentity.EnrollmentResponse{}, domain.Errorf(domain.CodeInvalid, "invalid agent certificate request")
	}
	keyHash, leafFingerprint := agentidentity.Fingerprint(csr.RawSubjectPublicKeyInfo), agentidentity.Fingerprint(leaf.Raw)
	var out agentidentity.EnrollmentResponse
	err = s.store.InTx(ctx, func(q store.Queries) error {
		now := s.now().UTC()
		m, err := q.MachineByID(ctx, id)
		if domain.IsNotFound(err) {
			return denied
		}
		if err != nil {
			return err
		}
		cur, err := q.AgentCertificate(ctx, m.TenantID, id)
		if domain.IsNotFound(err) {
			return denied
		}
		if err != nil {
			return err
		}
		if m.Region != s.enrollment.region || !cur.ValidAt(now) {
			return denied
		}
		parsed, err := x509.ParseCertificate(cur.Certificate)
		if err != nil {
			return err
		}
		switch {
		case leafFingerprint == cur.Fingerprint:
			if now.Before(agentidentity.RenewableAfter(parsed)) {
				return domain.Errorf(domain.CodeConflict, "this machine certificate isn't due for renewal yet")
			}
			if agentidentity.Fingerprint(parsed.RawSubjectPublicKeyInfo) == keyHash {
				return domain.Errorf(domain.CodeInvalid, "a renewed machine certificate needs a new key")
			}
			der, err := s.enrollment.ca.Issue(id, in.CSR, now)
			if err != nil {
				return err
			}
			next, err := x509.ParseCertificate(der)
			if err != nil {
				return err
			}
			cur = domain.AgentCertificate{MachineID: id, TenantID: m.TenantID, Fingerprint: agentidentity.Fingerprint(der), Certificate: der,
				NotBefore: next.NotBefore, NotAfter: next.NotAfter, PreviousFingerprint: cur.Fingerprint}
			if err := q.RenewAgentCertificate(ctx, cur, leafFingerprint); err != nil {
				if domain.IsNotFound(err) {
					return denied // revoked, or replaced by another renewal, since it was read
				}
				return err
			}
		case leafFingerprint == cur.PreviousFingerprint && agentidentity.Fingerprint(parsed.RawSubjectPublicKeyInfo) == keyHash:
			// The answer to this renewal was lost: send the same certificate again.
		default:
			return denied
		}
		out = agentidentity.EnrollmentResponse{MachineID: id, Certificate: cur.Certificate, CA: s.enrollment.ca.Certificate()}
		return nil
	})
	return out, err
}

// AgentMachineAllowed is for the runtime hub's cached remote inventory, so revoked or
// expired identities stop offering capacity without waiting for heartbeat expiry.
func (s *Service) AgentMachineAllowed(ctx context.Context, id uuid.UUID) error {
	if s.enrollment == nil {
		return domain.Errorf(domain.CodeUnauthenticated, "network agents are disabled")
	}
	return s.store.InTx(ctx, func(q store.Queries) error {
		m, err := q.MachineByID(ctx, id)
		if err != nil {
			return err
		}
		if m.Region != s.enrollment.region {
			return domain.Errorf(domain.CodeUnauthenticated, "agent region mismatch")
		}
		c, err := q.AgentCertificate(ctx, m.TenantID, id)
		if err != nil {
			return err
		}
		if !c.ValidAt(s.now()) {
			return domain.Errorf(domain.CodeUnauthenticated, "agent certificate is revoked or expired")
		}
		return nil
	})
}
