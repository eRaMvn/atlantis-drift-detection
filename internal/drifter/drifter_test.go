package drifter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cresta/atlantis-drift-detection/internal/atlantis"
	"github.com/cresta/atlantis-drift-detection/internal/notification"
	"github.com/cresta/atlantis-drift-detection/internal/processedcache"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Atlantis v0.36.0 wire formats (command.Result marshaled with default field names).
const driftBody = `{"Error":null,"Failure":"","ProjectResults":[{"RepoRelDir":"infra","Workspace":"default","Error":null,"Failure":"","PlanSuccess":{"TerraformOutput":"Plan: 1 to add, 0 to change, 0 to destroy.","LockURL":"","RePlanCmd":"","ApplyCmd":"","MergedAgain":false}}],"PlansDeleted":false}`
const erroredBody = `{"Error":null,"Failure":"","ProjectResults":[{"RepoRelDir":"infra","Workspace":"default","Error":{},"Failure":"","PlanSuccess":null}],"PlansDeleted":false}`

type spyNotification struct {
	mu        sync.Mutex
	planDrift []string
	temporary []string
}

func (s *spyNotification) PlanDrift(_ context.Context, dir, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.planDrift = append(s.planDrift, dir)
	return nil
}

func (s *spyNotification) TemporaryError(_ context.Context, dir, _ string, _ error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.temporary = append(s.temporary, dir)
	return nil
}

func (s *spyNotification) ExtraWorkspaceInRemote(_ context.Context, _, _ string) error   { return nil }
func (s *spyNotification) MissingWorkspaceInRemote(_ context.Context, _, _ string) error { return nil }

func (s *spyNotification) dirsNotified() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.planDrift...)
}

func (s *spyNotification) failuresNotified() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.temporary...)
}

var _ notification.Notification = (*spyNotification)(nil)

// routingClient returns an Atlantis client whose response depends on the
// requested directory: a dir containing "error" -> 500 errored project,
// "timeout" -> 504 gateway timeout (transient), anything else -> 200 with drift.
func routingClient(t *testing.T) *atlantis.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Paths []struct{ Directory, Workspace string }
		}
		_ = json.Unmarshal(body, &req)
		var dir string
		if len(req.Paths) > 0 {
			dir = req.Paths[0].Directory
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(dir, "error"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, erroredBody)
		case strings.Contains(dir, "timeout"):
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = io.WriteString(w, "<html><body>504 Gateway Time-out</body></html>")
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, driftBody)
		}
	}))
	t.Cleanup(srv.Close)
	return &atlantis.Client{AtlantisHostname: srv.URL, Token: "t", HTTPClient: srv.Client()}
}

func newTestDrifter(t *testing.T, spy *spyNotification, parallel int) *Drifter {
	return &Drifter{
		Logger:             zap.NewNop(),
		Repo:               "ClickHouse/example",
		AtlantisClient:     routingClient(t),
		ResultCache:        processedcache.Noop{},
		Notification:       spy,
		CacheValidDuration: time.Hour,
		ParallelRuns:       parallel,
	}
}

func TestFindDriftedWorkspaces_ContinuesPastFailures(t *testing.T) {
	spy := &spyNotification{}
	d := newTestDrifter(t, spy, 1)
	// Sorted order is a-error, b-timeout, c-drift. With sequential runs the drift
	// dir is processed last, so notifying it proves the run continued past the
	// two earlier failures instead of aborting on the first one.
	ws := atlantis.DirectoriesWithWorkspaces{
		"infra/a-error":   {"default"},
		"infra/b-timeout": {"default"},
		"infra/c-drift":   {"default"},
	}
	err := d.FindDriftedWorkspaces(context.Background(), ws)
	require.Error(t, err, "failed checks must surface as an error so the run exits non-zero")
	require.Contains(t, spy.dirsNotified(), "infra/c-drift",
		"the run must continue to later directories despite earlier failures")
	require.Contains(t, spy.failuresNotified(), "infra/b-timeout",
		"a transient check failure must be surfaced via the notification hook")
}

func TestFindDriftedWorkspaces_AggregatesFailuresConcurrently(t *testing.T) {
	spy := &spyNotification{}
	d := newTestDrifter(t, spy, 4)
	ws := atlantis.DirectoriesWithWorkspaces{
		"infra/a-error":   {"default"},
		"infra/b-timeout": {"default"},
		"infra/c-drift":   {"default"},
	}
	err := d.FindDriftedWorkspaces(context.Background(), ws)
	require.Error(t, err)
	require.Contains(t, err.Error(), "2 workspace", "both the errored and timed-out checks must be reported")
	require.Contains(t, spy.dirsNotified(), "infra/c-drift")
}
