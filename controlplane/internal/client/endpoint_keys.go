package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// Endpoint keys (ADR-0032): a key calls one model endpoint's API, and nothing else.

// EndpointKey is one of an endpoint's keys. Key is set only in the response that makes it.
type EndpointKey struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Prefix     string          `json:"prefix"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  time.Time       `json:"created_at"`
	ExpiresAt  *time.Time      `json:"expires_at"`
	LastUsedAt *time.Time      `json:"last_used_at"`
	RevokedAt  *time.Time      `json:"revoked_at"`
	Key        string          `json:"key"`
	JSON       json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the server's JSON beside the fields this client knows.
func (k *EndpointKey) UnmarshalJSON(b []byte) error {
	type fields EndpointKey
	if err := json.Unmarshal(b, (*fields)(k)); err != nil {
		return err
	}
	k.JSON = append(json.RawMessage(nil), b...)
	return nil
}

func (c *Client) EndpointKeys(ctx context.Context, id string) ([]EndpointKey, error) {
	path, err := workloadPath(id, "/keys")
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []EndpointKey `json:"items"`
	}
	err = c.getJSON(ctx, path, &out)
	return out.Items, err
}

// CreateEndpointKey makes a key for endpoint id, lasting days (0: until revoked). Its Key is shown
// only now.
func (c *Client) CreateEndpointKey(ctx context.Context, id, name string, days int) (EndpointKey, error) {
	path, err := workloadPath(id, "/keys")
	if err != nil {
		return EndpointKey{}, err
	}
	in := struct {
		Name          string `json:"name"`
		ExpiresInDays int    `json:"expires_in_days"`
	}{name, days}
	var out EndpointKey
	err = c.doJSON(ctx, http.MethodPost, path, in, &out)
	return out, err
}

func (c *Client) RevokeEndpointKey(ctx context.Context, id, keyID string) error {
	k, err := uuid.Parse(keyID)
	if err != nil {
		return fmt.Errorf("%q is not a key ID (run `einsora keys <endpoint>` to list them)", keyID)
	}
	path, err := workloadPath(id, "/keys/"+k.String())
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Access is a running workload's address: a notebook's one-time link, or an endpoint's API base URL.
func (c *Client) Access(ctx context.Context, id string) (string, error) {
	path, err := workloadPath(id, "/access")
	if err != nil {
		return "", err
	}
	var out struct {
		URL string `json:"url"`
	}
	err = c.doJSON(ctx, http.MethodPost, path, nil, &out)
	return out.URL, err
}
