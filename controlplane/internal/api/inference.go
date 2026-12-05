package api

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Model requests (ADR-0033): what the inference gateway counted, per endpoint and credential.

type inferenceRowView struct {
	WorkloadID       uuid.UUID         `json:"workload_id"`
	Workload         string            `json:"workload"`
	Via              domain.AuthMethod `json:"via"` // endpoint_key or token
	KeyID            *uuid.UUID        `json:"key_id,omitempty"`
	KeyName          string            `json:"key_name,omitempty"`
	KeyPrefix        string            `json:"key_prefix,omitempty"`
	Account          string            `json:"account"` // whom the requests acted for
	Requests         int64             `json:"requests"`
	Errors           int64             `json:"errors"`
	PromptTokens     int64             `json:"prompt_tokens"`
	CompletionTokens int64             `json:"completion_tokens"`
	Unreported       int64             `json:"unreported"` // succeeded without reporting tokens
	Limited          int64             `json:"limited"`    // refused for the key's rate limit, not in requests
}

func (s *Server) inferenceUsage(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	from, to, err := s.usagePeriod(r)
	if err != nil {
		return err
	}
	rows, err := s.svc.InferenceReport(r.Context(), p, from, to)
	if err != nil {
		return err
	}
	out := usageReportView[inferenceRowView]{From: from, To: to, Items: make([]inferenceRowView, len(rows))}
	for i, row := range rows {
		out.Items[i] = inferenceRowView{WorkloadID: row.WorkloadID, Workload: row.Workload, Via: row.Via, KeyName: row.KeyName,
			KeyPrefix: row.KeyPrefix, Account: row.Email, Requests: row.Requests, Errors: row.Errors,
			PromptTokens: row.PromptTokens, CompletionTokens: row.CompletionTokens, Unreported: row.Unreported,
			Limited: row.Limited}
		if row.KeyID != uuid.Nil {
			id := row.KeyID
			out.Items[i].KeyID = &id
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
