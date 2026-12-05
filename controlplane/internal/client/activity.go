package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// The activity log (ADR-0031): what people did in the team, through the API.

// ActivityEntry is one action, succeeded or refused.
type ActivityEntry struct {
	ID         int64     `json:"id"`
	At         time.Time `json:"at"`
	RequestID  string    `json:"request_id"`
	Actor      string    `json:"actor"`
	Credential string    `json:"credential"`
	Action     string    `json:"action"`
	Target     string    `json:"target"`
	Detail     string    `json:"detail"`
	Status     int       `json:"status"`
	Error      string    `json:"error"`
}

// ActivityPage is a page of the log, newest first; NextBefore asks for the older page after it.
type ActivityPage struct {
	Items      []ActivityEntry `json:"items"`
	NextBefore int64           `json:"next_before"`
	JSON       json.RawMessage `json:"-"`
}

// Activity is a page of the team's log (a member's own actions): limit entries (0: the server's
// default), older than before when it's set, of one member when user is a member's ID.
func (c *Client) Activity(ctx context.Context, before int64, limit int, user string) (ActivityPage, error) {
	q := url.Values{}
	if before > 0 {
		q.Set("before", strconv.FormatInt(before, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if user != "" {
		q.Set("user", user)
	}
	path := "/v1/activity"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return ActivityPage{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out ActivityPage
	if err := decodeKeeping(resp, &out, &out.JSON); err != nil {
		return ActivityPage{}, err
	}
	return out, nil
}

var activityExportName = regexp.MustCompile(`^einsora-activity-[a-z0-9-]{1,40}-\d{4}-\d{2}-\d{2}-\d{4}-\d{2}-\d{2}\.json$`)

// ExportActivity is the whole log over from to to (dates, both included; empty: this month so
// far), exactly as the server sent it, and the file name it suggests.
func (c *Client) ExportActivity(ctx context.Context, from, to string) (body []byte, filename string, err error) {
	resp, err := c.do(ctx, http.MethodGet, usagePath("/v1/activity/export", from, to), nil)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if body, err = io.ReadAll(io.LimitReader(resp.Body, MaxExportBytes+1)); err != nil {
		return nil, "", err
	}
	if len(body) > MaxExportBytes {
		return nil, "", fmt.Errorf("the export is larger than %d MiB: export a shorter period", MaxExportBytes>>20)
	}
	if !json.Valid(body) {
		return nil, "", errors.New("the server's export isn't valid JSON, so nothing was saved")
	}
	filename = "einsora-activity.json"
	if _, params, perr := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); perr == nil && activityExportName.MatchString(params["filename"]) {
		filename = params["filename"]
	}
	return body, filename, nil
}
