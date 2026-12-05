package service

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Model requests (ADR-0033): what the inference gateway counted per endpoint and credential.

// InferenceRow is one endpoint's requests by one credential over a report's period.
type InferenceRow struct {
	WorkloadID uuid.UUID
	Workload   string // the endpoint's name
	Via        domain.AuthMethod
	KeyID      uuid.UUID // for an endpoint key
	KeyName    string
	KeyPrefix  string
	Email      string // the account it acted for
	Requests   int64
	Errors     int64
	// Tokens as the model server reported them; Unreported counts successful requests that reported none.
	PromptTokens     int64
	CompletionTokens int64
	Unreported       int64
	Limited          int64 // refused for the key's rate limit (ADR-0034), not in Requests
}

// InferenceReport is the model requests to p's team's endpoints over [from, to): to the endpoints p
// may see (a member's own; every one for admins), deleted ones too.
func (s *Service) InferenceReport(ctx context.Context, p domain.Principal, from, to time.Time) ([]InferenceRow, error) {
	var out []InferenceRow
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		usage, err := q.InferenceUsage(ctx, t.ID, from, to)
		if err != nil || len(usage) == 0 {
			return err
		}
		workloads, err := q.ListWorkloadHistory(ctx, t.ID)
		if err != nil {
			return err
		}
		byID := make(map[uuid.UUID]domain.Workload, len(workloads))
		for _, w := range workloads {
			byID[w.ID] = w
		}
		emails, err := s.emails(ctx, q, t.ID)
		if err != nil {
			return err
		}
		keys := map[uuid.UUID]domain.EndpointKey{}
		listed := map[uuid.UUID]bool{}
		for _, u := range usage {
			w, ok := byID[u.WorkloadID]
			if !ok || !sees(p, w) {
				continue
			}
			row := InferenceRow{WorkloadID: w.ID, Workload: w.Name, Via: u.Via, Requests: u.Requests, Errors: u.Errors,
				PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, Unreported: u.Unreported, Limited: u.Limited}
			row.Email = emails[u.UserID]
			if row.Email == "" { // the owner, acting in another team
				if user, err := q.UserByID(ctx, u.UserID); err == nil && user.Role == domain.RoleOwner {
					row.Email = user.Email
				}
			}
			if u.Via == domain.AuthEndpointKey {
				if !listed[w.ID] {
					ks, err := q.ListEndpointKeys(ctx, t.ID, w.ID)
					if err != nil {
						return err
					}
					for _, k := range ks {
						keys[k.ID] = k
					}
					listed[w.ID] = true
				}
				k := keys[u.CredentialID]
				row.KeyID, row.KeyName, row.KeyPrefix = u.CredentialID, k.Name, k.Prefix
			}
			out = append(out, row)
		}
		slices.SortStableFunc(out, func(a, b InferenceRow) int {
			return cmp.Or(cmp.Compare(a.Workload, b.Workload), cmp.Compare(a.Via, b.Via), cmp.Compare(a.KeyName, b.KeyName), cmp.Compare(a.Email, b.Email))
		})
		return nil
	})
	return out, err
}
