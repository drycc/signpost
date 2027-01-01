package gc

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/sync"
)

// ManifestFetcher reads parsed OCI manifests from the authoritative registry.
type ManifestFetcher interface {
	FetchManifest(ctx context.Context, repo, digest string) (*origin.Manifest, error)
}

// ObjectStore is the mirror operations needed by garbage collection.
type ObjectStore interface {
	KeyPrefix() string
	ListObjects(ctx context.Context, prefix string) ([]sync.Object, error)
	Delete(ctx context.Context, keys []string) error
}

// Target is one configured mirror bucket.
type Target struct {
	Name  string
	Store ObjectStore
}

// TargetPlan is the exact object-deletion plan for one mirror.
type TargetPlan struct {
	Name    string        `json:"name"`
	Objects []sync.Object `json:"objects"`
	Bytes   int64         `json:"bytes"`
	Skipped int           `json:"skipped"`
}

// Plan is a point-in-time GHCR and mirror garbage-collection plan.
type Plan struct {
	GeneratedAt       time.Time    `json:"generated_at"`
	Cutoff            time.Time    `json:"cutoff"`
	Apply             bool         `json:"apply"`
	Packages          int          `json:"packages"`
	Versions          int          `json:"versions"`
	TaggedVersions    int          `json:"tagged_versions"`
	ProtectedUntagged int          `json:"protected_untagged"`
	DeleteVersions    []Version    `json:"delete_versions"`
	Targets           []TargetPlan `json:"targets"`
	liveManifests     map[string]bool
	manifestsByRepo   map[string]map[string]bool
	liveBlobs         map[string]bool
	liveTags          map[string]bool
}

// Service builds plans from one complete set of repository prefixes.
type Service struct {
	GitHub      GitHub
	Manifests   ManifestFetcher
	Targets     []Target
	Prefixes    []string
	OlderThan   time.Duration
	KeepDigests []string
	Now         func() time.Time
}

type manifestRef struct {
	repo   string
	digest string
}

// BuildPlan enumerates every live tag and recursively protects its complete
// OCI graph before considering any untagged version for deletion.
func (s *Service) BuildPlan(ctx context.Context) (*Plan, error) {
	if s.GitHub == nil || s.Manifests == nil {
		return nil, fmt.Errorf("gc: GitHub and manifest clients are required")
	}
	if s.OlderThan <= 0 {
		return nil, fmt.Errorf("gc: older-than must be positive")
	}
	if len(s.Prefixes) == 0 {
		return nil, fmt.Errorf("gc: at least one repository prefix is required")
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	generated := now().UTC()
	plan := &Plan{
		GeneratedAt: generated, Cutoff: generated.Add(-s.OlderThan),
		DeleteVersions: []Version{}, Targets: []TargetPlan{},
		liveManifests: map[string]bool{}, manifestsByRepo: map[string]map[string]bool{},
		liveBlobs: map[string]bool{}, liveTags: map[string]bool{},
	}
	keep := map[string]bool{}
	for _, digest := range s.KeepDigests {
		if _, err := sync.DigestHex(digest); err != nil {
			return nil, fmt.Errorf("gc: keep digest: %w", err)
		}
		keep[digest] = true
	}

	orgs := map[string]bool{}
	for _, prefix := range s.Prefixes {
		org, _, ok := strings.Cut(prefix, "/")
		if !ok || org == "" {
			return nil, fmt.Errorf("gc: invalid repository prefix %q", prefix)
		}
		orgs[org] = true
	}
	orgNames := make([]string, 0, len(orgs))
	for org := range orgs {
		orgNames = append(orgNames, org)
	}
	sort.Strings(orgNames)

	var packages []Package
	for _, org := range orgNames {
		listed, err := s.GitHub.ListPackages(ctx, org)
		if err != nil {
			return nil, fmt.Errorf("gc: list packages for %s: %w", org, err)
		}
		for _, pkg := range listed {
			if origin.IsRepositoryAllowed(s.Prefixes, pkg.Repository()) {
				packages = append(packages, pkg)
			}
		}
	}
	sort.Slice(packages, func(i, j int) bool { return packages[i].Repository() < packages[j].Repository() })
	plan.Packages = len(packages)

	var roots []manifestRef
	var candidates []Version
	untagged := 0
	for _, pkg := range packages {
		versions, err := s.GitHub.ListVersions(ctx, pkg.Org, pkg.Name)
		if err != nil {
			return nil, fmt.Errorf("gc: list versions for %s: %w", pkg.Repository(), err)
		}
		for _, version := range versions {
			version.Org, version.Package = pkg.Org, pkg.Name
			plan.Versions++
			ref := manifestRef{repo: pkg.Repository(), digest: version.Digest}
			if len(version.Tags) > 0 {
				plan.TaggedVersions++
				for _, tag := range version.Tags {
					plan.liveTags[pkg.Repository()+"/"+tag] = true
				}
				roots = append(roots, ref)
				continue
			}
			untagged++
			updated := version.UpdatedAt
			if updated.IsZero() {
				updated = version.CreatedAt
			}
			if keep[version.Digest] || updated.IsZero() || updated.After(plan.Cutoff) {
				roots = append(roots, ref)
			} else {
				candidates = append(candidates, version)
			}
		}
	}

	seen := map[manifestRef]bool{}
	fetched := map[manifestRef]*origin.Manifest{}
	fetch := func(ref manifestRef) (*origin.Manifest, error) {
		if manifest, ok := fetched[ref]; ok {
			return manifest, nil
		}
		manifest, err := s.Manifests.FetchManifest(ctx, ref.repo, ref.digest)
		if err != nil {
			return nil, fmt.Errorf("gc: fetch %s@%s: %w", ref.repo, ref.digest, err)
		}
		fetched[ref] = manifest
		return manifest, nil
	}
	walk := func(initial []manifestRef) error {
		queue := append([]manifestRef(nil), initial...)
		for len(queue) > 0 {
			ref := queue[0]
			queue = queue[1:]
			if seen[ref] {
				continue
			}
			manifest, err := fetch(ref)
			if err != nil {
				return err
			}
			seen[ref] = true
			plan.liveManifests[ref.digest] = true
			if plan.manifestsByRepo[ref.repo] == nil {
				plan.manifestsByRepo[ref.repo] = map[string]bool{}
			}
			plan.manifestsByRepo[ref.repo][ref.digest] = true
			for _, blob := range manifest.Blobs() {
				plan.liveBlobs[blob.Digest] = true
			}
			for _, child := range manifest.Children() {
				queue = append(queue, manifestRef{repo: ref.repo, digest: child.Digest})
			}
			if manifest.Subject != nil {
				queue = append(queue, manifestRef{repo: ref.repo, digest: manifest.Subject.Digest})
			}
		}
		return nil
	}
	if err := walk(roots); err != nil {
		return nil, err
	}

	// GHCR does not expose a referrers listing for every artifact. Inspect old
	// untagged manifests and retain any referrer chain whose subject is live.
	for {
		progress := false
		for _, version := range candidates {
			ref := manifestRef{repo: version.Repository(), digest: version.Digest}
			if seen[ref] {
				continue
			}
			manifest, err := fetch(ref)
			if err != nil {
				return nil, err
			}
			if manifest.Subject != nil && seen[manifestRef{repo: ref.repo, digest: manifest.Subject.Digest}] {
				if err := walk([]manifestRef{ref}); err != nil {
					return nil, err
				}
				progress = true
			}
		}
		if !progress {
			break
		}
	}

	for _, version := range candidates {
		if !seen[manifestRef{repo: version.Repository(), digest: version.Digest}] {
			plan.DeleteVersions = append(plan.DeleteVersions, version)
		}
	}
	sort.Slice(plan.DeleteVersions, func(i, j int) bool {
		if plan.DeleteVersions[i].Repository() != plan.DeleteVersions[j].Repository() {
			return plan.DeleteVersions[i].Repository() < plan.DeleteVersions[j].Repository()
		}
		return plan.DeleteVersions[i].ID < plan.DeleteVersions[j].ID
	})
	plan.ProtectedUntagged = untagged - len(plan.DeleteVersions)
	return plan, nil
}
