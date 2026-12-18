package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/the-maldridge/loto"
)

// CheckRequest is one machine's question to an external checker. The
// machine's full label set travels with it: the checker, not loto,
// decides which of its own checks apply.
type CheckRequest struct {
	Machine   string      `json:"machine"`
	Labels    loto.Labels `json:"labels"`
	Scope     string      `json:"scope"`
	Mode      loto.Mode   `json:"mode"`
	WorkClass string      `json:"work_class,omitempty"`
}

// CheckResult is the checker's verdict for one machine. A verdict
// that is missing from a batch response is a refusal, not a pass.
type CheckResult struct {
	Machine string `json:"machine"`
	Allow   bool   `json:"allow"`
	Reason  string `json:"reason,omitempty"`

	// RetryAfter is advisory text the checker offers the operator,
	// e.g. "10m" or a wall-clock time.
	RetryAfter string `json:"retry_after,omitempty"`
}

// Checker is an external authority consulted on the acquisition path
// before any lock is created. Expiry and release never consult a
// checker: loto never learns, from one, that a reboot failed.
//
// CheckBatch is batched per scope per acquisition request so that ten
// thousand self-reboots are ten thousand rows in one payload, not ten
// thousand round trips.
type Checker interface {
	CheckBatch(ctx context.Context, scope string, reqs []CheckRequest) ([]CheckResult, error)
}

// checkerTimeout resolves a scope's configured timeout to a duration.
func checkerTimeout(cfg loto.CheckerConfig) time.Duration {
	if cfg.TimeoutSeconds > 0 {
		return time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return loto.DefaultCheckTimeoutSeconds * time.Second
}

// WebhookChecker is the built-in Checker: a JSON-over-HTTP POST.
// Anything unreachable, slow, or vague fails closed, because an
// incident response that cannot confirm the machine is healthy should
// not proceed on the strength of silence.
type WebhookChecker struct {
	Name    string
	URL     string
	Timeout time.Duration
	Client  *http.Client
}

type webhookRequest struct {
	Scope    string         `json:"scope"`
	Requests []CheckRequest `json:"requests"`
}

type webhookResponse struct {
	Results []CheckResult `json:"results"`
}

// CheckBatch posts the whole batch to the checker's URL and maps the
// verdicts back onto the request order.
func (w *WebhookChecker) CheckBatch(ctx context.Context, scope string, reqs []CheckRequest) ([]CheckResult, error) {
	timeout := w.Timeout
	if timeout <= 0 {
		timeout = loto.DefaultCheckTimeoutSeconds * time.Second
	}
	client := w.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	body, err := json.Marshal(webhookRequest{Scope: scope, Requests: reqs})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("checker returned HTTP %d", resp.StatusCode)
	}
	var decoded webhookResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("checker response is not valid JSON: %w", err)
	}

	byMachine := make(map[string]CheckResult, len(decoded.Results))
	for _, r := range decoded.Results {
		byMachine[r.Machine] = r
	}
	results := make([]CheckResult, 0, len(reqs))
	for _, rq := range reqs {
		r, ok := byMachine[rq.Machine]
		if !ok {
			// A silent machine is a denied machine.
			results = append(results, CheckResult{
				Machine: rq.Machine,
				Reason:  "checker returned no verdict",
			})
			continue
		}
		results = append(results, r)
	}
	return results, nil
}

// checkerFor resolves a scope's checker configuration to a Checker.
// The factory hook exists for tests; production installs none and
// gets webhooks.
func (e *Engine) checkerFor(cfg loto.CheckerConfig) Checker {
	if e.checker != nil {
		return e.checker(cfg)
	}
	return &WebhookChecker{
		Name:    cfg.Name,
		URL:     cfg.URL,
		Timeout: checkerTimeout(cfg),
	}
}

// runChecks consults every checker attached to every scope that the
// named machines belong to, before any transaction opens. It returns
// the aggregated refusals; an empty slice means every checker allowed
// the request. Unreachable or silent checkers refuse, machine by
// machine: fail closed is the whole policy.
func (e *Engine) runChecks(ctx context.Context, names []string, req AcquireRequest) Refusals {
	var machines []loto.Machine
	if err := e.db.WithContext(ctx).Where("name IN ?", names).Find(&machines).Error; err != nil {
		return Refusals{{Reason: fmt.Sprintf("check preflight failed: %v", err)}}
	}

	present := make(map[string]bool, len(machines))
	for _, m := range machines {
		present[m.Name] = true
	}
	var refusals Refusals
	for _, name := range names {
		if !present[name] {
			refusals = append(refusals, Refusal{Machine: name, Reason: "no such machine", Permanent: true})
		}
	}

	if len(machines) == 0 {
		return refusals
	}

	ids := make([]uint, 0, len(machines))
	for _, m := range machines {
		ids = append(ids, m.ID)
	}

	var members []loto.ScopeMember
	if err := e.db.WithContext(ctx).Where("machine_id IN ?", ids).Find(&members).Error; err != nil {
		return append(refusals, Refusal{Reason: fmt.Sprintf("check preflight failed: %v", err)})
	}
	scopeIDs := make([]uint, 0, len(members))
	seen := make(map[uint]bool)
	for _, m := range members {
		if !seen[m.ScopeID] {
			seen[m.ScopeID] = true
			scopeIDs = append(scopeIDs, m.ScopeID)
		}
	}
	if len(scopeIDs) == 0 {
		return refusals
	}

	var scopes []loto.Scope
	if err := e.db.WithContext(ctx).Where("id IN ?", scopeIDs).Find(&scopes).Error; err != nil {
		return append(refusals, Refusal{Reason: fmt.Sprintf("check preflight failed: %v", err)})
	}

	for _, scope := range scopes {
		if len(scope.Checkers) == 0 {
			continue
		}
		inScope := make(map[uint]bool)
		for _, m := range members {
			if m.ScopeID == scope.ID {
				inScope[m.MachineID] = true
			}
		}
		var reqs []CheckRequest
		for _, m := range machines {
			if inScope[m.ID] {
				reqs = append(reqs, CheckRequest{
					Machine:   m.Name,
					Labels:    m.Labels,
					Scope:     scope.Name,
					Mode:      req.Mode,
					WorkClass: req.WorkClass,
				})
			}
		}
		if len(reqs) == 0 {
			continue
		}
		for _, cfg := range scope.Checkers {
			refusals = append(refusals, e.runChecker(ctx, cfg, scope.Name, reqs)...)
		}
	}
	return refusals
}

// runChecker asks one checker about one batch and turns its answer,
// or its failure, into refusals.
func (e *Engine) runChecker(ctx context.Context, cfg loto.CheckerConfig, scope string, reqs []CheckRequest) Refusals {
	checker := e.checkerFor(cfg)
	results, err := checker.CheckBatch(ctx, scope, reqs)
	if err != nil {
		out := make(Refusals, 0, len(reqs))
		for _, rq := range reqs {
			out = append(out, Refusal{
				Machine: rq.Machine,
				Scope:   scope,
				Reason:  fmt.Sprintf("checker %s unreachable: %v", cfg.Name, err),
			})
		}
		return out
	}

	byMachine := make(map[string]CheckResult, len(results))
	for _, r := range results {
		byMachine[r.Machine] = r
	}

	var refusals Refusals
	for _, rq := range reqs {
		r, ok := byMachine[rq.Machine]
		if !ok {
			refusals = append(refusals, Refusal{
				Machine: rq.Machine,
				Scope:   scope,
				Reason:  fmt.Sprintf("checker %s returned no verdict", cfg.Name),
			})
			continue
		}
		if r.Allow {
			continue
		}
		reason := r.Reason
		if reason == "" {
			reason = "denied"
		}
		if r.RetryAfter != "" {
			reason += " (retry after " + r.RetryAfter + ")"
		}
		refusals = append(refusals, Refusal{
			Machine: rq.Machine,
			Scope:   scope,
			Reason:  fmt.Sprintf("checker %s: %s", cfg.Name, reason),
		})
	}
	return refusals
}
