package sqlitestore

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Inference usage (ADR-0033).

func (q *queries) AddInferenceUsage(ctx context.Context, u domain.InferenceUsage) error {
	// Only for a workload of the stated tenant: the row's key has no tenant in it.
	res, err := q.db.ExecContext(ctx, `INSERT INTO inference_usage
		(tenant_id, workload_id, period_start, via, credential_id, user_id, requests, errors, prompt_tokens, completion_tokens, unreported,
			limited)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM workloads WHERE id = ? AND tenant_id = ?)
		ON CONFLICT (workload_id, period_start, via, credential_id) DO UPDATE SET
			requests = requests + excluded.requests, errors = errors + excluded.errors,
			prompt_tokens = prompt_tokens + excluded.prompt_tokens,
			completion_tokens = completion_tokens + excluded.completion_tokens,
			unreported = unreported + excluded.unreported, limited = limited + excluded.limited`,
		u.TenantID, u.WorkloadID, ts(u.PeriodStart), string(u.Via), u.CredentialID, u.UserID,
		u.Requests, u.Errors, u.PromptTokens, u.CompletionTokens, u.Unreported, u.Limited, u.WorkloadID, u.TenantID)
	return changed(res, err, "workload")
}

func (q *queries) InferenceUsage(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.InferenceUsage, error) {
	return collect(ctx, q, func(r scanner) (domain.InferenceUsage, error) {
		var u domain.InferenceUsage
		var via string
		err := r.Scan(&u.TenantID, &u.WorkloadID, &via, &u.CredentialID, &u.UserID, &u.Requests, &u.Errors,
			&u.PromptTokens, &u.CompletionTokens, &u.Unreported, &u.Limited)
		u.Via = domain.AuthMethod(via)
		return u, err
	}, `SELECT tenant_id, workload_id, via, credential_id, user_id, SUM(requests), SUM(errors), SUM(prompt_tokens),
			SUM(completion_tokens), SUM(unreported), SUM(limited)
		FROM inference_usage WHERE tenant_id = ? AND period_start >= ? AND period_start < ?
		GROUP BY tenant_id, workload_id, via, credential_id, user_id
		ORDER BY workload_id, via, credential_id`, tenantID, ts(from), ts(to))
}
