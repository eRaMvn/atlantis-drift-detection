package drifter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/cresta/atlantis-drift-detection/internal/atlantis"
	"github.com/cresta/atlantis-drift-detection/internal/atlantisgithub"
	"github.com/cresta/atlantis-drift-detection/internal/notification"
	"github.com/cresta/atlantis-drift-detection/internal/processedcache"
	"github.com/cresta/atlantis-drift-detection/internal/terraform"
	"github.com/cresta/gogit"
	"github.com/cresta/gogithub"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

type Drifter struct {
	Logger             *zap.Logger
	Repo               string
	Cloner             *gogit.Cloner
	GithubClient       gogithub.GitHub
	Terraform          *terraform.Client
	Notification       notification.Notification
	AtlantisClient     *atlantis.Client
	ResultCache        processedcache.ProcessedCache
	CacheValidDuration time.Duration
	DirectoryWhitelist []string
	SkipWorkspaceCheck bool
	ParallelRuns       int
}

func (d *Drifter) Drift(ctx context.Context) error {
	repo, err := atlantisgithub.CheckOutTerraformRepo(ctx, d.GithubClient, d.Cloner, d.Repo)
	if err != nil {
		return fmt.Errorf("failed to checkout repo %s: %w", d.Repo, err)
	}
	d.Terraform.Directory = repo.Location()
	defer func() {
		if err := os.RemoveAll(repo.Location()); err != nil {
			d.Logger.Warn("failed to cleanup repo", zap.Error(err))
		}
	}()
	cfg, err := atlantis.ParseRepoConfigFromDir(repo.Location())
	if err != nil {
		return fmt.Errorf("failed to parse repo config: %w", err)
	}
	workspaces := atlantis.ConfigToWorkspaces(cfg)
	// Run both phases even if the first reports failures, so one slow/erroring
	// phase doesn't mask results from the other, then join any errors.
	var errs []error
	if err := d.FindDriftedWorkspaces(ctx, workspaces); err != nil {
		errs = append(errs, fmt.Errorf("failed to find drifted workspaces: %w", err))
	}
	if err := d.FindExtraWorkspaces(ctx, workspaces); err != nil {
		errs = append(errs, fmt.Errorf("failed to find extra workspaces: %w", err))
	}
	return errors.Join(errs...)
}

func (d *Drifter) shouldSkipDirectory(dir string) bool {
	if len(d.DirectoryWhitelist) == 0 {
		return false
	}
	for _, whitelist := range d.DirectoryWhitelist {
		if dir == whitelist {
			return false
		}
	}
	return true
}

type errFunc func(ctx context.Context) error

func (d *Drifter) drainAndExecute(ctx context.Context, toRun []errFunc) error {
	if d.ParallelRuns <= 1 {
		for _, r := range toRun {
			if err := r(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	from := make(chan errFunc)
	eg, egctx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		for _, r := range toRun {
			select {
			case from <- r:
			case <-egctx.Done():
				return egctx.Err()
			}
		}
		close(from)
		return nil
	})
	for i := 0; i < d.ParallelRuns; i++ {
		eg.Go(func() error {
			for {
				select {
				case <-egctx.Done():
					return egctx.Err()
				case r, ok := <-from:
					if !ok {
						return nil
					}
					if err := r(egctx); err != nil {
						return err
					}
				}
			}
		})
	}
	return eg.Wait()
}

func (d *Drifter) FindDriftedWorkspaces(ctx context.Context, ws atlantis.DirectoriesWithWorkspaces) error {
	// A failure checking one workspace must not abort the whole run. Collect
	// per-workspace failures (safely across parallel runs) and report them as a
	// single aggregated error once every workspace has been attempted.
	var failuresMu sync.Mutex
	var failures []error
	recordFailure := func(err error) {
		failuresMu.Lock()
		defer failuresMu.Unlock()
		failures = append(failures, err)
	}
	runningFunc := func(dir string) errFunc {
		return func(ctx context.Context) error {
			if d.shouldSkipDirectory(dir) {
				d.Logger.Info("Skipping directory", zap.String("dir", dir))
				return nil
			}
			workspaces := ws[dir]
			d.Logger.Info("Checking for drifted workspaces", zap.String("dir", dir))
			for _, workspace := range workspaces {
				cacheKey := &processedcache.ConsiderDriftChecked{
					Dir:       dir,
					Workspace: workspace,
				}
				cacheVal, err := d.ResultCache.GetDriftCheckResult(ctx, cacheKey)
				if err != nil {
					// The cache is a best-effort optimization; a read failure must not
					// abort the run -- treat it as a miss and check the workspace.
					d.Logger.Warn("failed to read drift cache, rechecking", zap.String("dir", dir), zap.String("workspace", workspace), zap.Error(err))
					cacheVal = nil
				}
				if cacheVal != nil {
					if time.Since(cacheVal.When) < d.CacheValidDuration {
						d.Logger.Info("Skipping workspace, already checked", zap.String("dir", dir), zap.String("workspace", workspace))
						continue
					}
					d.Logger.Info("Cache expired, checking again", zap.String("dir", dir), zap.String("workspace", workspace), zap.Duration("cache-age", time.Since(cacheVal.When)), zap.Duration("cache-valid-duration", d.CacheValidDuration))
					if err := d.ResultCache.DeleteDriftCheckResult(ctx, cacheKey); err != nil {
						d.Logger.Warn("failed to delete expired drift cache entry", zap.String("dir", dir), zap.String("workspace", workspace), zap.Error(err))
					}
				}

				pr, err := d.AtlantisClient.PlanSummary(ctx, &atlantis.PlanSummaryRequest{
					Repo:      d.Repo,
					Ref:       "main",
					Type:      "Github",
					Dir:       dir,
					Workspace: workspace,
				})
				if err != nil {
					wrapped := fmt.Errorf("failed to get plan summary for (%s#%s): %w", dir, workspace, err)
					var tmp atlantis.TemporaryError
					if errors.As(err, &tmp) && tmp.Temporary() {
						d.Logger.Warn("Temporary error checking workspace, skipping", zap.String("dir", dir), zap.String("workspace", workspace), zap.Error(err))
						// The TemporaryError hook is for exactly this transient/unknown
						// case; do not route definitive errors through it.
						if nerr := d.Notification.TemporaryError(ctx, dir, workspace, err); nerr != nil {
							d.Logger.Warn("failed to send temporary-error notification", zap.String("dir", dir), zap.String("workspace", workspace), zap.Error(nerr))
						}
					} else {
						d.Logger.Error("Failed to check workspace for drift, skipping", zap.String("dir", dir), zap.String("workspace", workspace), zap.Error(err))
					}
					recordFailure(wrapped)
					continue
				}
				if err := d.ResultCache.StoreDriftCheckResult(ctx, cacheKey, &processedcache.DriftCheckValue{
					When:  time.Now(),
					Error: "",
					Drift: pr.HasChanges(),
				}); err != nil {
					// Best-effort: failing to cache the result must not skip the drift
					// notification below or abort the run.
					d.Logger.Warn("failed to store drift cache result", zap.String("dir", dir), zap.String("workspace", workspace), zap.Error(err))
				}
				if pr.IsLocked() {
					d.Logger.Info("Plan is locked, skipping drift check", zap.String("dir", dir))
					continue
				}
				if pr.HasChanges() {
					if err := d.Notification.PlanDrift(ctx, dir, workspace); err != nil {
						// A lost drift alert is a real failure to surface, but it should
						// not abort the remaining workspaces.
						d.Logger.Error("failed to notify of plan drift", zap.String("dir", dir), zap.String("workspace", workspace), zap.Error(err))
						recordFailure(fmt.Errorf("failed to notify of plan drift in (%s#%s): %w", dir, workspace, err))
						continue
					}
				}
			}
			return nil
		}
	}
	runs := make([]errFunc, 0)
	for _, dir := range ws.SortedKeys() {
		runs = append(runs, runningFunc(dir))
	}
	if err := d.drainAndExecute(ctx, runs); err != nil {
		return err
	}
	if len(failures) > 0 {
		// Each failure is already logged individually above; surface the count and
		// the first one so the run exits non-zero with a concise reason.
		return fmt.Errorf("drift check failed for %d workspace(s); first failure: %w", len(failures), failures[0])
	}
	return nil
}

func (d *Drifter) FindExtraWorkspaces(ctx context.Context, ws atlantis.DirectoriesWithWorkspaces) error {
	if d.SkipWorkspaceCheck {
		return nil
	}
	runFunc := func(dir string) errFunc {
		return func(ctx context.Context) error {
			if d.shouldSkipDirectory(dir) {
				d.Logger.Info("Skipping directory", zap.String("dir", dir))
				return nil
			}
			cacheKey := &processedcache.ConsiderWorkspacesChecked{
				Dir: dir,
			}
			cacheVal, err := d.ResultCache.GetRemoteWorkspaces(ctx, cacheKey)
			if err != nil {
				return fmt.Errorf("failed to get cache value for %s: %w", dir, err)
			}
			if cacheVal != nil {
				if time.Since(cacheVal.When) < d.CacheValidDuration {
					d.Logger.Info("Skipping directory, in cache", zap.String("dir", dir))
					return nil
				}
				d.Logger.Info("Cache expired, checking again", zap.String("dir", dir), zap.Duration("cache-age", time.Since(cacheVal.When)), zap.Duration("cache-valid-duration", d.CacheValidDuration))
				if err := d.ResultCache.DeleteRemoteWorkspaces(ctx, cacheKey); err != nil {
					return fmt.Errorf("failed to delete cache value for %s: %w", dir, err)
				}
			}
			workspaces := ws[dir]
			d.Logger.Info("Checking for extra workspaces", zap.String("dir", dir))
			if err := d.Terraform.Init(ctx, dir); err != nil {
				return fmt.Errorf("failed to init workspace %s: %w", dir, err)
			}
			var expectedWorkspaces []string
			expectedWorkspaces = append(expectedWorkspaces, workspaces...)
			expectedWorkspaces = append(expectedWorkspaces, "default")
			remoteWorkspaces, err := d.Terraform.ListWorkspaces(ctx, dir)
			if err != nil {
				return fmt.Errorf("failed to list workspaces in %s: %w", dir, err)
			}
			for _, w := range remoteWorkspaces {
				if !contains(expectedWorkspaces, w) {
					if err := d.Notification.ExtraWorkspaceInRemote(ctx, dir, w); err != nil {
						return fmt.Errorf("failed to notify of extra workspace %s in %s: %w", w, dir, err)
					}
				}
			}
			if err := d.ResultCache.StoreRemoteWorkspaces(ctx, cacheKey, &processedcache.WorkspacesCheckedValue{
				Workspaces: remoteWorkspaces,
				When:       time.Now(),
			}); err != nil {
				return fmt.Errorf("failed to store cache value for %s: %w", dir, err)
			}
			return nil
		}
	}
	runs := make([]errFunc, 0)
	for _, dir := range ws.SortedKeys() {
		runs = append(runs, runFunc(dir))
	}
	return d.drainAndExecute(ctx, runs)
}

func contains(workspaces []string, w string) bool {
	for _, workspace := range workspaces {
		if workspace == w {
			return true
		}
	}
	return false
}
