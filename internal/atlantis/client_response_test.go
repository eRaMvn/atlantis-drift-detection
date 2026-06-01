package atlantis

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// newCannedClient returns a Client whose Atlantis server always responds with
// the given status code and body. This lets us pin the exact behaviour of
// PlanSummary against the real Atlantis API wire format without a live server.
func newCannedClient(t *testing.T, status int, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{
		AtlantisHostname: srv.URL,
		Token:            "test-token",
		HTTPClient:       srv.Client(),
	}
}

func planRequest() *PlanSummaryRequest {
	return &PlanSummaryRequest{Repo: "ClickHouse/example", Ref: "main", Type: "Github", Dir: "infra/foo", Workspace: "default"}
}

// Atlantis marshals command.Result with default Go field names (capitalised,
// no json tags). These constants mirror that exact wire format for v0.36.0.

const planWithChangesBody = `{"Error":null,"Failure":"","ProjectResults":[{"Command":1,"RepoRelDir":"infra/foo","Workspace":"default","Error":null,"Failure":"","PlanSuccess":{"TerraformOutput":"Terraform will perform the following actions:\n\n  # aws_s3_bucket.foo will be created\n\nPlan: 1 to add, 0 to change, 0 to destroy.","LockURL":"http://atlantis/lock","RePlanCmd":"atlantis plan -d infra/foo","ApplyCmd":"atlantis apply -d infra/foo","MergedAgain":false}}],"PlansDeleted":false}`

const planNoChangesBody = `{"Error":null,"Failure":"","ProjectResults":[{"Command":1,"RepoRelDir":"infra/foo","Workspace":"default","Error":null,"Failure":"","PlanSuccess":{"TerraformOutput":"No changes. Your infrastructure matches the configuration.","LockURL":"","RePlanCmd":"","ApplyCmd":"","MergedAgain":false}}],"PlansDeleted":false}`

const planLockedBody = `{"Error":null,"Failure":"","ProjectResults":[{"Command":1,"RepoRelDir":"infra/foo","Workspace":"default","Error":null,"Failure":"This project is currently locked by an unapplied plan from pull #123. To continue, delete the lock from #123 or apply that plan and merge the pull request.","PlanSuccess":null}],"PlansDeleted":false}`

// An errored project: Atlantis sets a non-null Error (which marshals from the
// error interface, commonly as {}) and returns HTTP 500 because HasErrors().
const planErroredProjectBody = `{"Error":null,"Failure":"","ProjectResults":[{"Command":1,"RepoRelDir":"infra/foo","Workspace":"default","Error":{},"Failure":"","PlanSuccess":null}],"PlansDeleted":false}`

func TestPlanSummary_DetectsChanges(t *testing.T) {
	c := newCannedClient(t, http.StatusOK, planWithChangesBody)
	res, err := c.PlanSummary(context.Background(), planRequest())
	require.NoError(t, err)
	require.Len(t, res.Summaries, 1, "the project result must be decoded")
	require.True(t, res.HasChanges(), "a plan with adds/changes/destroys must report drift")
	require.False(t, res.IsLocked())
}

func TestPlanSummary_NoChanges(t *testing.T) {
	c := newCannedClient(t, http.StatusOK, planNoChangesBody)
	res, err := c.PlanSummary(context.Background(), planRequest())
	require.NoError(t, err)
	require.Len(t, res.Summaries, 1, "the project result must be decoded")
	require.False(t, res.HasChanges(), "a 'No changes' plan must not report drift")
}

func TestPlanSummary_Locked(t *testing.T) {
	// Atlantis marks any project Failure as HasErrors(), so a locked project is
	// returned as HTTP 500 even though it is a known non-drift state for this
	// client.
	c := newCannedClient(t, http.StatusInternalServerError, planLockedBody)
	res, err := c.PlanSummary(context.Background(), planRequest())
	require.NoError(t, err)
	require.Len(t, res.Summaries, 1, "the locked project result must be decoded")
	require.True(t, res.Summaries[0].HasLock)
	require.True(t, res.IsLocked())
}

func TestPlanSummary_ErroredProjectReturnsError(t *testing.T) {
	// Atlantis returns 500 with a decodable body when a project plan errors.
	c := newCannedClient(t, http.StatusInternalServerError, planErroredProjectBody)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err, "an errored project must surface as an error, not a silent no-drift")
}

func TestPlanSummary_GatewayTimeoutIsTemporary(t *testing.T) {
	// A reverse proxy / ingress in front of Atlantis returns 504 with an HTML
	// body when the synchronous plan exceeds its timeout. This must be treated
	// as a transient error so a single slow plan does not crash the whole run.
	body := `<html><head><title>504 Gateway Time-out</title></head><body>gw-timeout-marker</body></html>`
	c := newCannedClient(t, http.StatusGatewayTimeout, body)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	var tmp TemporaryError
	require.True(t, errors.As(err, &tmp) && tmp.Temporary(), "504 gateway timeout must be a temporary error")
}

func TestPlanSummary_BadGatewayIsTemporary(t *testing.T) {
	body := `<html><body>502 Bad Gateway</body></html>`
	c := newCannedClient(t, http.StatusBadGateway, body)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	var tmp TemporaryError
	require.True(t, errors.As(err, &tmp) && tmp.Temporary(), "502 bad gateway must be a temporary error")
}

func TestPlanSummary_InvalidServerJSONIsTemporary(t *testing.T) {
	c := newCannedClient(t, http.StatusInternalServerError, `500`)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	var tmp TemporaryError
	require.True(t, errors.As(err, &tmp) && tmp.Temporary(), "invalid 5xx JSON must be a temporary error")
	require.Contains(t, err.Error(), "body:500")
}

func TestPlanSummary_ClientTimeoutIsTemporary(t *testing.T) {
	// A synchronous plan that runs longer than the client timeout must surface
	// as a temporary error, not a fatal one, so the run can move on.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, planNoChangesBody)
	}))
	t.Cleanup(srv.Close)
	c := &Client{AtlantisHostname: srv.URL, Token: "t", HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}}
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	var tmp TemporaryError
	require.True(t, errors.As(err, &tmp) && tmp.Temporary(), "a request timeout must be a temporary error")
}

func TestPlanSummary_ErrorIncludesResponseBody(t *testing.T) {
	// When decoding fails the error must include the actual response body so the
	// failure is diagnosable; today the body is drained before it is printed.
	body := `<html><body>unique-body-marker-9f3c</body></html>`
	c := newCannedClient(t, http.StatusGatewayTimeout, body)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	require.Contains(t, err.Error(), "unique-body-marker-9f3c", "the response body must be preserved in the error message")
}

func TestPlanSummary_ControllerAPIErrorReturnsError(t *testing.T) {
	// Controller-level Atlantis failures are not command.Result values; they use
	// a lowercase {"error": "..."} shape from apiReportError.
	body := `{"error":"failed to build command: project was not found"}`
	c := newCannedClient(t, http.StatusInternalServerError, body)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	require.Contains(t, err.Error(), "project was not found")
}

func TestPlanSummary_EmptyProjectResultsReturnsError(t *testing.T) {
	body := `{"Error":null,"Failure":"","ProjectResults":[],"PlansDeleted":false}`
	c := newCannedClient(t, http.StatusOK, body)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	require.Contains(t, err.Error(), "returned no project results")
}

func TestPlanSummary_MixedLockAndChangesOn500NotDiscarded(t *testing.T) {
	// Atlantis returns HTTP 500 whenever any project is non-successful, which
	// includes a locked project. A request mapping to multiple projects can thus
	// come back as 500 with one locked + one changed project; the valid parsed
	// result must be returned (drift detected), not discarded as a server error.
	body := `{"Error":null,"Failure":"","ProjectResults":[` +
		`{"RepoRelDir":"infra/foo","Workspace":"default","Error":null,"Failure":"This project is currently locked by an unapplied plan from pull #1.","PlanSuccess":null},` +
		`{"RepoRelDir":"infra/foo","Workspace":"other","Error":null,"Failure":"","PlanSuccess":{"TerraformOutput":"Plan: 1 to add, 0 to change, 0 to destroy."}}` +
		`],"PlansDeleted":false}`
	c := newCannedClient(t, http.StatusInternalServerError, body)
	res, err := c.PlanSummary(context.Background(), planRequest())
	require.NoError(t, err, "a 500 carrying valid parsed project results must not be discarded")
	require.Len(t, res.Summaries, 2)
	require.True(t, res.HasChanges(), "the unlocked changed project must still report drift")
	require.False(t, res.IsLocked())
}

func TestPlanSummary_ErroredProjectMessageIsReadable(t *testing.T) {
	// Atlantis marshals its error interface to "{}"; the surfaced message must
	// be a readable hint, not a bare "{}".
	c := newCannedClient(t, http.StatusInternalServerError, planErroredProjectBody)
	_, err := c.PlanSummary(context.Background(), planRequest())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "errored: {}")
	require.Contains(t, err.Error(), "Atlantis")
}
