package atlantis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/runatlantis/atlantis/server/controllers"
	"github.com/runatlantis/atlantis/server/events/models"
)

type Client struct {
	AtlantisHostname string
	Token            string
	HTTPClient       *http.Client
}

type PlanSummaryRequest struct {
	Repo      string
	Ref       string
	Type      string
	Dir       string
	Workspace string
}

type PlanResult struct {
	Summaries []PlanSummary
}

type PlanSummary struct {
	HasLock bool
	Summary string
}

func (p *PlanResult) HasChanges() bool {
	for _, summary := range p.Summaries {
		if summary.HasLock {
			continue
		}
		if !strings.Contains(summary.Summary, "No changes. ") {
			return true
		}
	}
	return false
}

func (p *PlanResult) IsLocked() bool {
	if len(p.Summaries) == 0 {
		return false
	}
	for _, summary := range p.Summaries {
		if !summary.HasLock {
			return false
		}
	}
	return true
}

type possiblyTemporaryError struct {
	error
}

type TemporaryError interface {
	Temporary() bool
	error
}

type errorResponse struct {
	Error string `json:"error"`
}

// resultResponse mirrors the JSON that Atlantis's /api/plan endpoint emits.
// Atlantis marshals command.Result with default (capitalised) Go field names,
// so the tags below match that wire format exactly. The Error fields are
// json.RawMessage rather than the upstream `error` interface because an
// interface value cannot be JSON-decoded (the source of the original "JSON
// parsing issues"). Mirroring only the fields we actually use also keeps this
// client decoupled from unrelated churn in the atlantis structs across
// versions. APIError is the separate lowercase controller-level error shape
// returned by Atlantis before it has a command.Result to marshal.
type resultResponse struct {
	Error          json.RawMessage `json:"Error"`
	Failure        string          `json:"Failure"`
	ProjectResults []projectResult `json:"ProjectResults"`
	APIError       string          `json:"error"`
}

type projectResult struct {
	RepoRelDir  string              `json:"RepoRelDir"`
	Workspace   string              `json:"Workspace"`
	Error       json.RawMessage     `json:"Error"`
	Failure     string              `json:"Failure"`
	PlanSuccess *models.PlanSuccess `json:"PlanSuccess"`
}

// hasJSONError reports whether a raw JSON value represents a present error,
// i.e. it is neither absent nor the literal null.
func hasJSONError(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

// errorText renders a raw JSON error value for humans. Atlantis's error fields
// are Go `error` interfaces, and a plain error has no exported fields, so it
// marshals to "{}" -- carrying no detail. Surface a clearer hint in that case
// rather than printing a bare "{}".
func errorText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "{}" {
		return "no detail provided by the Atlantis API (check the Atlantis server logs)"
	}
	return s
}

// isRetryableRequestError reports whether a transport-level error returned by
// HTTPClient.Do is transient (a timeout against a slow synchronous plan, a
// deadline exceeded). It deliberately checks the non-deprecated Timeout()
// rather than relying on net.Error.Temporary().
func isRetryableRequestError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

func (p *possiblyTemporaryError) Temporary() bool {
	return true
}

// maybeTemporary wraps err as a transient (retryable) error when the HTTP
// status is 5xx, otherwise returns it unchanged. Atlantis's API only returns
// JSON objects, so a 5xx we could not interpret as a normal plan result is
// almost always a proxy/ingress timeout (502/504) or an overloaded server
// (503) -- transient -- whereas a 4xx is a definitive client error. Keeping the
// rule here means the temporary-vs-fatal policy lives in exactly one place.
func maybeTemporary(statusCode int, err error) error {
	if statusCode >= http.StatusInternalServerError {
		return &possiblyTemporaryError{err}
	}
	return err
}

// responseDetail formats the diagnostic suffix used in plan-response errors. The
// body is included so a failure (e.g. an HTML gateway error page) is readable
// in the logs.
func responseDetail(resp *http.Response, body string) string {
	return fmt.Sprintf("(code:%d)(status:%s)(body:%s)", resp.StatusCode, resp.Status, body)
}

func (c *Client) PlanSummary(ctx context.Context, req *PlanSummaryRequest) (*PlanResult, error) {
	planBody := controllers.APIRequest{
		Repository: req.Repo,
		Ref:        req.Ref,
		Type:       req.Type,
		Paths: []struct {
			Directory string
			Workspace string
		}{
			{
				Directory: req.Dir,
				Workspace: req.Workspace,
			},
		},
	}
	planBodyJSON, err := json.Marshal(planBody)
	if err != nil {
		return nil, fmt.Errorf("error marshalling plan body: %w", err)
	}
	destination := fmt.Sprintf("%s/api/plan", c.AtlantisHostname)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, destination, strings.NewReader(string(planBodyJSON)))
	if err != nil {
		return nil, fmt.Errorf("error parsing destination: %w", err)
	}
	httpReq.Header.Set("X-Atlantis-Token", c.Token)
	httpReq = httpReq.WithContext(ctx)

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		reqErr := fmt.Errorf("error making plan request to %s: %w", destination, err)
		// A timeout against a slow synchronous plan is transient; flag it so the
		// run skips this workspace rather than treating it as a hard failure.
		if isRetryableRequestError(err) {
			return nil, &possiblyTemporaryError{reqErr}
		}
		return nil, reqErr
	}
	var fullBody bytes.Buffer
	if _, err := io.Copy(&fullBody, resp.Body); err != nil {
		return nil, fmt.Errorf("unable to read response body: %w", err)
	}
	if err := resp.Body.Close(); err != nil {
		return nil, fmt.Errorf("unable to close response body: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		var errResp errorResponse
		if err := json.NewDecoder(&fullBody).Decode(&errResp); err != nil {
			return nil, fmt.Errorf("unauthorized request to %s: %w", destination, err)
		}
		return nil, fmt.Errorf("unauthorized request to %s: %s", destination, errResp.Error)
	}

	// Decode from a copy of the body so the original bytes are preserved for the
	// error message below; json.Decoder consumes the reader as it parses.
	var bodyResult resultResponse
	if err := json.NewDecoder(bytes.NewReader(fullBody.Bytes())).Decode(&bodyResult); err != nil {
		// A 5xx whose body does not decode (an HTML error page, a bare number, an
		// empty body) is almost always from a proxy/ingress in front of Atlantis
		// or an overloaded server; maybeTemporary classifies it.
		retErr := fmt.Errorf("error decoding plan response%s: %w", responseDetail(resp, fullBody.String()), err)
		return nil, maybeTemporary(resp.StatusCode, retErr)
	}

	// A server-level error/failure (as opposed to a per-project one).
	if errPresent := hasJSONError(bodyResult.Error); errPresent || bodyResult.Failure != "" {
		msg := bodyResult.Failure
		if errPresent {
			msg = errorText(bodyResult.Error)
		}
		srvErr := fmt.Errorf("atlantis plan request to %s failed (code:%d): %s", destination, resp.StatusCode, msg)
		return nil, maybeTemporary(resp.StatusCode, srvErr)
	}
	if bodyResult.APIError != "" {
		// A controller-level error (e.g. apiReportError) carries an HTTP status;
		// a 5xx here is the same transient class as the paths above.
		apiErr := fmt.Errorf("atlantis plan request to %s failed (code:%d): %s", destination, resp.StatusCode, bodyResult.APIError)
		return nil, maybeTemporary(resp.StatusCode, apiErr)
	}
	if len(bodyResult.ProjectResults) == 0 {
		noResults := fmt.Errorf("atlantis plan request to %s returned no project results %s", destination, responseDetail(resp, fullBody.String()))
		return nil, maybeTemporary(resp.StatusCode, noResults)
	}

	var ret PlanResult
	for _, result := range bodyResult.ProjectResults {
		if result.Failure != "" {
			if strings.Contains(result.Failure, "This project is currently locked ") {
				ret.Summaries = append(ret.Summaries, PlanSummary{HasLock: true})
				continue
			}
			return nil, fmt.Errorf("project %s (workspace %s) plan failed: %s", result.RepoRelDir, result.Workspace, result.Failure)
		}
		if hasJSONError(result.Error) {
			return nil, fmt.Errorf("project %s (workspace %s) plan errored: %s", result.RepoRelDir, result.Workspace, errorText(result.Error))
		}
		if result.PlanSuccess != nil {
			ret.Summaries = append(ret.Summaries, PlanSummary{Summary: result.PlanSuccess.Summary()})
			continue
		}
		return nil, fmt.Errorf("project %s (workspace %s) returned no plan result", result.RepoRelDir, result.Workspace)
	}
	// Every project decoded cleanly into a lock or a plan summary, so the result
	// is authoritative regardless of HTTP status: Atlantis returns 500 whenever
	// any project is non-successful (which includes a locked project), so a
	// non-200 here is expected and must not discard a valid, parsed result.
	return &ret, nil
}
