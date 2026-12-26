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
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	// RequestsPerMinute is the key's rate limit (ADR-0034); 0 for none.
	RequestsPerMinute int             `json:"requests_per_minute"`
	Key               string          `json:"key"`
	JSON              json.RawMessage `json:"-"`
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

// CreateEndpointKey makes a key for endpoint id, lasting days (0: until revoked), limited to
// requestsPerMinute (0: no limit). Its Key is shown only now.
func (c *Client) CreateEndpointKey(ctx context.Context, id, name string, days, requestsPerMinute int) (EndpointKey, error) {
	path, err := workloadPath(id, "/keys")
	if err != nil {
		return EndpointKey{}, err
	}
	in := struct {
		Name              string `json:"name"`
		ExpiresInDays     int    `json:"expires_in_days"`
		RequestsPerMinute int    `json:"requests_per_minute"`
	}{name, days, requestsPerMinute}
	var out EndpointKey
	err = c.doJSON(ctx, http.MethodPost, path, in, &out)
	return out, err
}

// SetEndpointKeyLimit sets key keyID's rate limit to requestsPerMinute (0: none; ADR-0034).
func (c *Client) SetEndpointKeyLimit(ctx context.Context, id, keyID string, requestsPerMinute int) error {
	path, err := keyPath(id, keyID)
	if err != nil {
		return err
	}
	in := struct {
		RequestsPerMinute int `json:"requests_per_minute"`
	}{requestsPerMinute}
	resp, err := c.do(ctx, http.MethodPatch, path, in)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func keyPath(id, keyID string) (string, error) {
	k, err := uuid.Parse(keyID)
	if err != nil {
		return "", fmt.Errorf("%q is not a key ID (run `einsora keys <endpoint>` to list them)", keyID)
	}
	return workloadPath(id, "/keys/"+k.String())
}

func (c *Client) RevokeEndpointKey(ctx context.Context, id, keyID string) error {
	path, err := keyPath(id, keyID)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Access is a running workload's address: a notebook's one-time link, an endpoint's API base URL, or
// where a VM's SSH connections go (SSH).
func (c *Client) Access(ctx context.Context, id string) (string, error) {
	a, err := c.access(ctx, id)
	return a.URL, err
}

type access struct {
	URL    string `json:"url"`
	Ticket string `json:"ticket"` // a VM's: opens one SSH connection
}

func (c *Client) access(ctx context.Context, id string) (access, error) {
	path, err := workloadPath(id, "/access")
	if err != nil {
		return access{}, err
	}
	var out access
	err = c.doJSON(ctx, http.MethodPost, path, nil, &out)
	return out, err
}
