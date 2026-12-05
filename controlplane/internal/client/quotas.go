package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

// GPU limits and usage reports (ADR-0030).

// Quota is one class's limits in the team, with what's in use.
type Quota struct {
	GPUClass string `json:"gpu_class"`
	Team     struct {
		MaxGPUs int `json:"max_gpus"`
		InUse   int `json:"in_use"`
	} `json:"team"`
	PerPersonMaxGPUs *int `json:"per_person_max_gpus"` // nil: none
	You              *struct {
		MaxGPUs *int `json:"max_gpus"` // nil: no cap beyond the team's
		Own     bool `json:"own"`
		InUse   int  `json:"in_use"`
	} `json:"you"`
}

// AccountLimit is one account's own cap on a class (admins see them).
type AccountLimit struct {
	UserID   string `json:"user_id"`
	Email    string `json:"email"`
	GPUClass string `json:"gpu_class"`
	MaxGPUs  int    `json:"max_gpus"`
	InUse    int    `json:"in_use"`
}

// Quotas is the team's limits.
type Quotas struct {
	Items    []Quota        `json:"items"`
	Accounts []AccountLimit `json:"accounts"`
	// JSON is the response exactly as the server sent it, for -json output.
	JSON json.RawMessage `json:"-"`
}

func (c *Client) Quotas(ctx context.Context) (Quotas, error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/quotas", nil)
	if err != nil {
		return Quotas{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out Quotas
	if err := decodeKeeping(resp, &out, &out.JSON); err != nil {
		return Quotas{}, err
	}
	return out, nil
}

// QuotaChange changes the team's limits on a class: MaxGPUs (the owner only) if set, and, if
// SetPerPerson, the cap per person (nil removes it).
type QuotaChange struct {
	MaxGPUs      *int
	SetPerPerson bool
	PerPerson    *int
}

func (c *Client) SetTeamQuota(ctx context.Context, class string, ch QuotaChange) error {
	in := map[string]any{}
	if ch.MaxGPUs != nil {
		in["max_gpus"] = *ch.MaxGPUs
	}
	if ch.SetPerPerson {
		in["per_person_max_gpus"] = ch.PerPerson // nil sends null
	}
	resp, err := c.do(ctx, http.MethodPatch, "/v1/quotas/"+url.PathEscape(class), in)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// SetAccountLimit gives the member with id their own cap on class; nil removes it.
func (c *Client) SetAccountLimit(ctx context.Context, id, class string, max *int) error {
	u, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("%q is not a member ID (run `einsora members` to list them)", id)
	}
	path := "/v1/members/" + u.String() + "/quotas/" + url.PathEscape(class)
	var resp *http.Response
	if max == nil {
		resp, err = c.do(ctx, http.MethodDelete, path, nil)
	} else {
		resp, err = c.do(ctx, http.MethodPut, path, map[string]int{"max_gpus": *max})
	}
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// UsageRow is what one account ran of one class in one region, over a report's period.
type UsageRow struct {
	UserID     string `json:"user_id"` // empty: workloads made without a local account
	Email      string `json:"email"`
	GPUClass   string `json:"gpu_class"`
	Region     string `json:"region"`
	Workloads  int    `json:"workloads"`
	Seconds    int64  `json:"seconds"`
	GPUSeconds int64  `json:"gpu_seconds"`
}

// TeamUsage is what one team ran of one class.
type TeamUsage struct {
	Team       Team   `json:"team"`
	GPUClass   string `json:"gpu_class"`
	Workloads  int    `json:"workloads"`
	Seconds    int64  `json:"seconds"`
	GPUSeconds int64  `json:"gpu_seconds"`
}

// UsageReport is usage over [From, To): hours of what ran, never money.
type UsageReport[T any] struct {
	From  time.Time       `json:"from"`
	To    time.Time       `json:"to"`
	Items []T             `json:"items"`
	JSON  json.RawMessage `json:"-"`
}

func usagePath(path, from, to string) string {
	q := url.Values{}
	if from != "" {
		q.Set("from", from)
	}
	if to != "" {
		q.Set("to", to)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return path
}

// Usage is the caller's usage report: their own, or, for a team's admins, the team's, by person.
// from and to are dates (YYYY-MM-DD, both included); empty means this month so far.
func (c *Client) Usage(ctx context.Context, from, to string) (UsageReport[UsageRow], error) {
	return usageReport[UsageRow](ctx, c, usagePath("/v1/usage", from, to))
}

// TeamsUsage is every team's usage, per class, for the instance's owner.
func (c *Client) TeamsUsage(ctx context.Context, from, to string) (UsageReport[TeamUsage], error) {
	return usageReport[TeamUsage](ctx, c, usagePath("/v1/usage/teams", from, to))
}

func usageReport[T any](ctx context.Context, c *Client, path string) (UsageReport[T], error) {
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return UsageReport[T]{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out UsageReport[T]
	if err := decodeKeeping(resp, &out, &out.JSON); err != nil {
		return UsageReport[T]{}, err
	}
	return out, nil
}

// decodeKeeping decodes resp's JSON body into dst, keeping the bytes in raw.
func decodeKeeping(resp *http.Response, dst any, raw *json.RawMessage) error {
	var b json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		return err
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return err
	}
	*raw = b
	return nil
}

// InferenceRow is one endpoint's model requests by one credential (ADR-0033).
type InferenceRow struct {
	WorkloadID       string `json:"workload_id"`
	Workload         string `json:"workload"`
	Via              string `json:"via"` // endpoint_key or token
	KeyName          string `json:"key_name"`
	KeyPrefix        string `json:"key_prefix"`
	Account          string `json:"account"`
	Requests         int64  `json:"requests"`
	Errors           int64  `json:"errors"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	Unreported       int64  `json:"unreported"`
	Limited          int64  `json:"limited"` // refused for the key's rate limit (ADR-0034)
}

// InferenceUsage is the model requests to the caller's endpoints (the team's, for its admins).
func (c *Client) InferenceUsage(ctx context.Context, from, to string) (UsageReport[InferenceRow], error) {
	return usageReport[InferenceRow](ctx, c, usagePath("/v1/usage/requests", from, to))
}
