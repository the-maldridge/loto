// Package client is the CLI's talk to the loto API: one JSON request
// per command, refusals decoded into something a human can read.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/the-maldridge/loto/api"
)

// Client talks to one loto server.
type Client struct {
	// BaseURL is the server's origin, e.g. http://loto.example.org.
	BaseURL string

	// Token is a bearer token for automation. Empty means the caller
	// is expected to have authenticated another way, which for the CLI
	// means it will not work; the server's answer says so.
	Token string

	// User and Password sign requests with HTTP Basic, which makes the
	// caller a human holder: the server decides holder kind from how a
	// request authenticated, and a password is what a person carries.
	// Token wins when both are set.
	User, Password string

	// HTTP is the transport. Nil means a sensible default.
	HTTP *http.Client
}

// Acquire locks the named machines. A refusal comes back as an error
// whose message is the full aggregated report, and as a typed
// *Refusals for callers that want the structure.
func (c *Client) Acquire(ctx context.Context, params api.AcquireParams) (*api.AcquireResponse, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/api/v1/locks", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnprocessableEntity {
		var refusals api.AcquireResponse
		if err := json.NewDecoder(resp.Body).Decode(&refusals); err != nil {
			return nil, fmt.Errorf("server refused and sent an unreadable report: %w", err)
		}
		return nil, &Refusals{Refusals: refusals.Refusals}
	}
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var out api.AcquireResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListLocks reports held locks, optionally filtered by machine name.
func (c *Client) ListLocks(ctx context.Context, machine string) ([]api.Lock, error) {
	path := "/api/v1/locks"
	if machine != "" {
		path += "?machine=" + url.QueryEscape(machine)
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var out struct {
		Locks []api.Lock `json:"locks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Locks, nil
}

// Renew extends a held lock by ttl.
func (c *Client) Renew(ctx context.Context, id uint, ttl time.Duration) (*api.Lock, error) {
	body, err := json.Marshal(api.RenewParams{TTLSeconds: int64(ttl.Seconds())})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/api/v1/locks/"+strconv.FormatUint(uint64(id), 10)+"/renew", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var out api.Lock
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Release removes a lock. any widens the release to another holder's
// lock and requires the server to grant LOTO:RELEASE-ANY.
func (c *Client) Release(ctx context.Context, id uint, any bool) error {
	path := "/api/v1/locks/" + strconv.FormatUint(uint64(id), 10)
	if any {
		path += "?any=true"
	}
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkStatus(resp)
}

// Events queries the audit trail.
func (c *Client) Events(ctx context.Context, machine string, limit int) ([]api.Event, error) {
	q := url.Values{}
	if machine != "" {
		q.Set("machine", machine)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/api/v1/events"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	var out struct {
		Events []api.Event `json:"events"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Events, nil
}

// Refusals is the structured form of a refused acquisition.
type Refusals struct {
	Refusals []api.Refusal
}

// Retryable reports whether waiting could change the answer: nothing in
// the report is permanent.
func (r *Refusals) Retryable() bool {
	for _, x := range r.Refusals {
		if x.Permanent {
			return false
		}
	}
	return true
}

func (r *Refusals) Error() string {
	if len(r.Refusals) == 0 {
		return "acquisition refused"
	}
	msg := "acquisition refused:"
	for _, x := range r.Refusals {
		switch {
		case x.Machine != "" && x.Scope != "":
			msg += fmt.Sprintf(" %s/%s: %s;", x.Machine, x.Scope, x.Reason)
		case x.Machine != "":
			msg += fmt.Sprintf(" %s: %s;", x.Machine, x.Reason)
		case x.Scope != "":
			msg += fmt.Sprintf(" scope %s: %s;", x.Scope, x.Reason)
		default:
			msg += " " + x.Reason + ";"
		}
	}
	return msg
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	} else if c.User != "" {
		req.SetBasicAuth(c.User, c.Password)
	}

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return httpClient.Do(req)
}

// checkStatus turns a non-2xx answer into an error carrying the
// server's own words when it sent any.
func checkStatus(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	var envelope api.ErrorEnvelope
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if len(body) > 0 {
		json.Unmarshal(body, &envelope)
	}
	if envelope.Error != "" {
		return fmt.Errorf("%s: %s", resp.Status, envelope.Error)
	}
	return fmt.Errorf("%s", resp.Status)
}
