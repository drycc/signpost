# Registry Garbage Collection Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add a safe, reference-aware `signctl gc` for untagged GHCR versions and signpost S3 mirrors, release it, and deploy a dry-run collector.

**Architecture:** `internal/gc` builds a global manifest/blob reachability graph from GHCR package versions and OCI manifests, then plans exact deletions. `internal/sync` supplies S3 object metadata and batch deletion. `cmd/signctl` wires configuration, credentials, JSON reports, and an explicit apply mode.

**Tech Stack:** Go 1.27 standard library, existing AWS SDK S3 client, existing origin manifest parser, hermetic `httptest` fakes.

**Spec:** `docs/specs/2027-01-01-registry-gc-design.md`

## Global Constraints

- Dry-run is the default and production starts dry-run only.
- Never delete an untagged index child, recent artifact, live referrer/subject, shared live blob, malformed key, or object with unknown age.
- Any read error aborts rather than weakening the live set.
- No new third-party dependencies and no changes to the daemon credential boundary.
- All tracked text and commits are English; commits use `type(scope): subject`.

## Review Focus

- An old untagged multi-architecture child must survive while its parent index is tagged.
- A recent untagged artifact must retain its blobs even if it has no tag.
- A shared blob must survive when any repository still references it.
- A version that gains a tag between planning and apply must not be deleted.
- An S3 object with a missing timestamp must survive; an S3 read failure must abort all deletion.

---

### Task 1: S3 deletion primitives and OCI subjects

**Files:**
- Modify: `internal/sync/s3.go`, `internal/sync/s3_test.go`
- Modify: `internal/origin/manifest.go`, `internal/origin/manifest_test.go`

**Interfaces:**
- Produces: `sync.Object{Key string, Size int64, LastModified time.Time}`, `(*S3Writer).ListObjects(context.Context, string) ([]Object, error)`, and `(*S3Writer).Delete(context.Context, []string) error`.
- Produces: `origin.Manifest.Subject *Descriptor`; existing `Blobs`, `Children`, and `List` behavior remains compatible.

- [ ] Add failing tests for paginated object metadata, 1000-key batch deletes, per-key S3 errors, and parsing an optional manifest `subject` descriptor.
- [ ] Run `go test ./internal/sync ./internal/origin` and confirm the new tests fail because the APIs/field do not exist.
- [ ] Implement `ListObjects` as the detailed form of `List`, `DeleteObjects` batches of at most 1000, and subject parsing/validation.
- [ ] Run `go test ./internal/sync ./internal/origin` and confirm all tests pass.
- [ ] Commit `feat(gc): add object deletion primitives`.

### Task 2: GHCR API and reachability planner

**Files:**
- Create: `internal/gc/github.go`, `internal/gc/github_test.go`
- Create: `internal/gc/plan.go`, `internal/gc/plan_test.go`

**Interfaces:**
- Produces: `Package`, `Version`, and a `GitHub` interface supporting package/version listing, single-version reads, and version deletion.
- Produces: `ManifestFetcher`, `Target`, `Service`, and `Plan`; `Service` reads prefixes and cutoff and returns GHCR/S3 candidates plus internal live digest/tag sets.

- [ ] Add fake-GitHub tests for pagination, slash-escaped package names, timestamps/tags, authorization, and delete responses.
- [ ] Add planner tests proving tagged roots, old untagged index children, recent untagged roots, keep-digests, live referrers/subjects, and orphan candidates are classified correctly; a tagged fetch error must abort.
- [ ] Run `go test ./internal/gc` and confirm the new tests fail for missing implementation.
- [ ] Implement the GitHub REST client and full-prefix recursive planner with deterministic sorting.
- [ ] Run `go test ./internal/gc` and confirm all tests pass.
- [ ] Commit `feat(gc): plan untagged GHCR cleanup`.

### Task 3: Mirror plans, apply safeguards, CLI, and documentation

**Files:**
- Create: `internal/gc/run.go`, `internal/gc/run_test.go`
- Modify: `cmd/signctl/main.go`, `cmd/signctl/main_test.go`
- Modify: `README.md`, `AGENTS.md`, `docs/specs/design.md`

**Interfaces:**
- Consumes: Task 1 S3 APIs and Task 2 planner interfaces.
- Produces: `signctl gc [-config sync.yaml] [--older-than 168h] [--keep-digest digest]... [--report path] [--apply]`.

- [ ] Add failing tests for S3 age filtering, global shared blobs, stale tag snapshots, malformed keys, missing timestamps, dry-run side-effect freedom, per-version apply revalidation, and the fresh scan before S3 deletion.
- [ ] Add a CLI test for the new command and required `GHCR_PAT`/duration validation.
- [ ] Run `go test ./internal/gc ./cmd/signctl` and confirm the tests fail for missing behavior.
- [ ] Implement JSON reporting, exact S3 deletion plans, apply-only deletes, second full scan, and CLI wiring. Document operator usage, token scopes, and remove GC from out-of-scope lists.
- [ ] Run `go test ./internal/gc ./cmd/signctl`, then `make test`; confirm all pass.
- [ ] Commit `feat(gc): add reference-aware signctl gc`.

### Task 4: Independent review and release verification

**Files:**
- Review: complete diff and the design's Review Focus cases.

- [ ] Run `make test`, `make build`, and `CGO_ENABLED=0 go build ./...`.
- [ ] Request one fresh whole-branch review; fix Critical/Important findings with failing tests first.
- [ ] Run `make test-external` and record whether `GHCR_PAT` external checks ran or skipped; do not run destructive apply against production.
- [ ] Run the required restore drill against a scratch registry and verify its digest checks; never use the production registry as a restore target.
- [ ] Squash the implementation checkpoints into one feature commit, review the release workflows, and prepare v0.4.0 only after all checks are green.

### Task 5: Devops integration and dry-run rollout

**Files:**
- Modify in sibling `devops`: `docker-compose.yaml`, `.env.example`, `README.md`, `AGENTS.md`
- Add a dedicated named report volume and a `signpost-gc` service pinned to `ghcr.io/drycc/signpost:0.4.0`.

**Interfaces:**
- Consumes: released `signctl gc` and the existing rendered `/etc/signpost/sync.yaml`.

- [ ] Add the daily dry-run service with `SIGNPOST_GC_GITHUB_TOKEN` mapped to `GHCR_PAT`, `SIGNPOST_GC_OLDER_THAN` defaulting to `168h`, and a report volume. Do not pass `--apply`.
- [ ] Validate compose rendering and shell syntax; verify no secret literal is present.
- [ ] Commit and push signpost main, tag v0.4.0, wait for release and multi-arch image workflows, then commit/push devops.
- [ ] Add the GC token to `/opt/devops/.env`, pull the published image, run a manual dry-run, inspect the report, and only then start the daily dry-run service.
- [ ] Verify `signpost` remains healthy, the report volume is populated, no GHCR/OSS delete occurred, and record the release/deployment evidence.
