package pgstore

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Inference usage (ADR-0033).

func (q *queries) AddInferenceUsage(ctx context.Context, u domain.InferenceUsage) error {
	// Only for a workload of the stated tenant: the row's key has no tenant in it.
	tag, err := q.db.Exec(ctx, `INSERT INTO inference_usage
		(tenant_id, workload_id, period_start, via, credential_id, user_id, requests, errors, prompt_tokens, completion_tokens, unreported,
			limited)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12 WHERE EXISTS (SELECT 1 FROM workloads WHERE id = $2 AND tenant_id = $1)
		ON CONFLICT (workload_id, period_start, via, credential_id) DO UPDATE SET
			requests = inference_usage.requests + EXCLUDED.requests, errors = inference_usage.errors + EXCLUDED.errors,
			prompt_tokens = inference_usage.prompt_tokens + EXCLUDED.prompt_tokens,
			completion_tokens = inference_usage.completion_tokens + EXCLUDED.completion_tokens,
			unreported = inference_usage.unreported + EXCLUDED.unreported,
			limited = inference_usage.limited + EXCLUDED.limited`,
		u.TenantID, u.WorkloadID, u.PeriodStart, string(u.Via), u.CredentialID, u.UserID,
		u.Requests, u.Errors, u.PromptTokens, u.CompletionTokens, u.Unreported, u.Limited)
	return changed(tag, err, "workload")
}

func (q *queries) InferenceUsage(ctx context.Context, tenantID uuid.UUID, from, to time.Time) ([]domain.InferenceUsage, error) {
	rows, err := q.db.Query(ctx, `
		SELECT tenant_id, workload_id, via, credential_id, user_id, SUM(requests)::bigint, SUM(errors)::bigint,
			SUM(prompt_tokens)::bigint, SUM(completion_tokens)::bigint, SUM(unreported)::bigint,
			SUM(limited)::bigint
		FROM inference_usage WHERE tenant_id = $1 AND period_start >= $2 AND period_start < $3
		GROUP BY tenant_id, workload_id, via, credential_id, user_id
		ORDER BY workload_id, via, credential_id`, tenantID, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.InferenceUsage, error) {
		var u domain.InferenceUsage
		var via string
		err := r.Scan(&u.TenantID, &u.WorkloadID, &via, &u.CredentialID, &u.UserID, &u.Requests, &u.Errors,
			&u.PromptTokens, &u.CompletionTokens, &u.Unreported, &u.Limited)
		u.Via = domain.AuthMethod(via)
		return u, err
	})
}
