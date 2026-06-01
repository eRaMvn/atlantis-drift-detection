# AGENTS.md

Instructions for coding agents working in this repository.

## Project Overview

This is a Go module, `github.com/cresta/atlantis-drift-detection`, for detecting Terraform drift in repositories managed by Atlantis. The main binary clones a configured Terraform repo, reads its `atlantis.yaml`, calls Atlantis plan summary APIs for each configured project/workspace, checks remote Terraform workspaces, and sends notifications through zap logs, Slack webhooks, and optionally a GitHub workflow. DynamoDB can be used as a cache for recently processed drift and workspace checks.

The GitHub Action in `action.yml` runs a prebuilt Docker image. The `Dockerfile` builds the Go binary and packages it with Terraform.

## Repository Layout

- `cmd/atlantis-drift-detection/main.go`: CLI entry point, environment loading, client wiring, and top-level run configuration.
- `internal/drifter`: orchestration for cloning, parsing Atlantis config, checking drift, checking extra workspaces, caching, and notification.
- `internal/atlantis`: Atlantis API client and `atlantis.yaml` parsing helpers.
- `internal/atlantisgithub`: GitHub checkout helpers.
- `internal/terraform`: wrapper around Terraform CLI commands.
- `internal/notification`: zap, Slack webhook, GitHub workflow, and multi-notification implementations.
- `internal/processedcache`: cache interface, no-op cache, DynamoDB cache, and cache tests.
- `internal/testhelper`: shared helpers for tests that optionally read `.env`.
- `example.env`: local development configuration example. Do not commit `.env`.

## Common Commands

- Format Go code: `go fmt ./...`
- Run all tests: `go test ./...`
- Run focused package tests: `go test ./internal/<package>`
- Run one test: `go test -run TestName ./internal/<package>`
- Build the binary: `go build ./cmd/atlantis-drift-detection`
- Build the Docker image: `docker build -t atlantis-drift-detection .`

Some tests are integration-style and read root `.env` through `internal/testhelper`. Tests that depend on Atlantis, Slack, DynamoDB, or GitHub should skip when their required environment variables are absent. Terraform package tests also need the `terraform` binary available on `PATH`.

Only run `go mod tidy` when imports or module dependencies actually change.

## Configuration And Secrets

Runtime configuration is environment-driven; see `README.md` and `example.env` for the supported variables. Required production values include `REPO`, `ATLANTIS_HOST`, and `ATLANTIS_TOKEN`.

Never commit `.env`, tokens, Slack webhook URLs, GitHub app private keys, or real Terraform repository credentials. Avoid adding secrets to test fixtures, logs, examples, or generated output.

## Coding Conventions

- Keep changes scoped to the package responsible for the behavior being changed.
- Preserve the existing package boundaries: orchestration in `internal/drifter`, external service wrappers in their own packages, and process setup in `cmd/atlantis-drift-detection`.
- Prefer context-aware functions and propagate `context.Context` through external calls.
- Wrap returned errors with useful context and `%w`.
- Use zap structured logging for runtime diagnostics.
- Keep processing order deterministic where user-visible behavior or tests can observe it; existing code uses sorted Atlantis directories.
- Use interfaces or small fakes around external systems when adding tests.
- Do not rename environment variables, change GitHub Action behavior, or update the published Docker image reference unless that is the requested change.

## Testing Guidance

- Use `github.com/stretchr/testify/require`, matching the current tests.
- Unit tests should avoid real Atlantis, AWS, GitHub, Slack, or Terraform calls unless the test is intentionally integration-style.
- Integration tests that need external services should use `testhelper.ReadEnvFile(t, "../../")` and `testhelper.EnvOrSkip`.
- When changing drift or cache behavior, cover both cache-hit and cache-miss paths where practical.
- When changing notification behavior, verify that `notification.Multi` still fans out errors in the intended way.
