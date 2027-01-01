# Registry garbage collection design

## Intent

Remove untagged GHCR package versions and their unreferenced mirror data without
breaking tagged multi-architecture images, shared blobs, recent untagged
artifacts, or signatures and attestations. The operator interface is
`signctl gc`; the managed collector supports both report-only and apply modes.

## Rules

- Without `--apply`, the command performs no deletes and writes a plan.
- `GHCR_PAT` is required. Planning needs `read:packages`; `--apply` also needs
  `delete:packages`. Registry pulls are anonymous by default; `GHCR_USERNAME`
  enables Basic authentication with the same PAT for origins that require it.
- The default protection window is 168h (7 days), configurable with
  `--older-than`. Recent untagged versions and objects are protected.
- Every configured repository prefix is scanned. A partial repository scan must
  never be used to delete global object-storage content.
- Tagged manifest indexes are walked recursively. Untagged index children,
  recent untagged manifests, explicitly kept digests, and OCI subjects of live
  referrers remain live. A referrer whose subject is live remains live too.
- Blob and manifest liveness is global across repositories because mirror keys
  are content addresses. A digest shared by a live and an orphan artifact is
  retained.
- Mirror cleanup is limited to `<prefix>sha256/`,
  `<prefix>manifests/sha256/`, and `<prefix>tags/`. Other keys are untouched.
  Only objects whose S3 `LastModified` is older than the cutoff are candidates;
  an unknown timestamp or malformed key is retained.
- Any package/version enumeration, live manifest fetch, or object listing error
  aborts the run. Errors never make an artifact look unreferenced.
- `--apply` revalidates each GHCR version immediately before deletion and skips
  one that became tagged. It performs a fresh full reachability scan before any
  S3 deletion. Apply should run with publication quiesced because GHCR offers no
  atomic compare-and-delete operation.
- Reports are JSON when `--report` is supplied and contain no credentials.
  Human-readable stdout summarizes candidates and bytes by target.

## Interface

```text
signctl gc [-config <sync.yaml>] [--older-than 168h]
           [--keep-digest sha256:<64 hex>]... [--report <path>] [--apply]
```

The command reads repository prefixes, origin coordinates, and mirror targets
from `sync.yaml`. It supports GHCR origins only. It does not change `signpostd`
or `syncd`, and it never exposes cloud credentials to `signpostd`.

## Rollout

Devops runs the collector in the signpost container at startup and every 24
hours. `GC_APPLY=false` selects report-only mode; `GC_APPLY=true` enables actual
deletion after the reference analysis and apply safeguards. Production requires
`delete:packages` and OSS `DeleteObject` permission in addition to read access.
The latest JSON report is retained in a dedicated volume. `mxcr-ocimirror` is a
separate cache and is outside this collector's scope.

## Alternatives

A standalone devops script was rejected because it would duplicate OCI parsing
and mirror key rules. Bucket lifecycle expiry was rejected because object age
cannot prove that a digest is unreferenced. A reference-aware collector inside
signpost reuses the existing origin and S3 implementations and can be tested
hermetically.
