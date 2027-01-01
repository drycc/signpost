package gc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/sync"
)

// Run writes a complete plan and, only when apply is true, executes it.
func (s *Service) Run(ctx context.Context, apply bool, stdout, report io.Writer) error {
	plan, err := s.BuildPlan(ctx)
	if err != nil {
		return err
	}
	if err := s.addTargetPlans(ctx, plan); err != nil {
		return err
	}
	plan.Apply = apply
	if report != nil {
		encoder := json.NewEncoder(report)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(plan); err != nil {
			return fmt.Errorf("gc: write report: %w", err)
		}
	}
	mode := "dry-run"
	if apply {
		mode = "apply"
	}
	_, _ = fmt.Fprintf(stdout, "gc: mode=%s packages=%d versions=%d tagged=%d protected_untagged=%d\n",
		mode, plan.Packages, plan.Versions, plan.TaggedVersions, plan.ProtectedUntagged)
	_, _ = fmt.Fprintf(stdout, "gc: GHCR candidates=%d\n", len(plan.DeleteVersions))
	objectCount := 0
	for _, target := range plan.Targets {
		objectCount += len(target.Objects)
		_, _ = fmt.Fprintf(stdout, "gc: target=%s objects=%d bytes=%d skipped=%d\n",
			target.Name, len(target.Objects), target.Bytes, target.Skipped)
	}
	if !apply {
		_, _ = fmt.Fprintln(stdout, "gc: dry-run complete; no deletions performed")
		return nil
	}
	if len(plan.DeleteVersions) == 0 && objectCount == 0 {
		_, _ = fmt.Fprintln(stdout, "gc: no deletion candidates")
		return nil
	}

	deleted, skipped, err := s.applyVersions(ctx, plan.DeleteVersions)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "gc: GHCR deleted=%d skipped=%d\n", deleted, skipped)

	// Re-scan after GHCR changes. Any old untagged versions that remain are
	// explicitly protected from this S3 pass; only versions actually removed
	// from GHCR may lose their mirror data.
	freshService := *s
	fresh, err := freshService.BuildPlan(ctx)
	if err != nil {
		return fmt.Errorf("gc: fresh scan before S3 deletion: %w", err)
	}
	if len(fresh.DeleteVersions) > 0 {
		keep := append([]string(nil), freshService.KeepDigests...)
		for _, version := range fresh.DeleteVersions {
			keep = append(keep, version.Digest)
		}
		freshService.KeepDigests = keep
		fresh, err = freshService.BuildPlan(ctx)
		if err != nil {
			return fmt.Errorf("gc: protect remaining GHCR versions: %w", err)
		}
	}
	if err := freshService.addTargetPlans(ctx, fresh); err != nil {
		return fmt.Errorf("gc: fresh S3 plan: %w", err)
	}
	for _, target := range fresh.Targets {
		keys := make([]string, 0, len(target.Objects))
		for _, object := range target.Objects {
			keys = append(keys, object.Key)
		}
		store := freshService.target(target.Name).Store
		if err := store.Delete(ctx, keys); err != nil {
			return fmt.Errorf("gc: delete from target %s: %w", target.Name, err)
		}
		_, _ = fmt.Fprintf(stdout, "gc: target=%s deleted=%d bytes=%d\n", target.Name, len(keys), target.Bytes)
	}
	_, _ = fmt.Fprintln(stdout, "gc: apply complete")
	return nil
}

func (s *Service) target(name string) Target {
	for _, target := range s.Targets {
		if target.Name == name {
			return target
		}
	}
	return Target{}
}

func (s *Service) applyVersions(ctx context.Context, versions []Version) (deleted, skipped int, err error) {
	for _, version := range versions {
		current, err := s.GitHub.GetVersion(ctx, version.Org, version.Package, version.ID)
		if errors.Is(err, ErrVersionNotFound) {
			skipped++
			continue
		}
		if err != nil {
			return deleted, skipped, fmt.Errorf("gc: revalidate %s version %d: %w", version.Repository(), version.ID, err)
		}
		if len(current.Tags) > 0 || current.Digest != version.Digest {
			skipped++
			continue
		}
		if err := s.GitHub.DeleteVersion(ctx, version.Org, version.Package, version.ID); err != nil {
			return deleted, skipped, fmt.Errorf("gc: delete %s version %d: %w", version.Repository(), version.ID, err)
		}
		deleted++
	}
	return deleted, skipped, nil
}

func (s *Service) addTargetPlans(ctx context.Context, plan *Plan) error {
	plan.Targets = []TargetPlan{}
	targets := append([]Target(nil), s.Targets...)
	sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	for _, target := range targets {
		if target.Store == nil {
			return fmt.Errorf("gc: target %s has no object store", target.Name)
		}
		targetPlan := TargetPlan{Name: target.Name, Objects: []sync.Object{}}
		prefix := target.Store.KeyPrefix()
		for _, category := range []string{"tags/", "manifests/sha256/", "sha256/"} {
			objects, err := target.Store.ListObjects(ctx, prefix+category)
			if err != nil {
				return fmt.Errorf("gc: list %s in target %s: %w", category, target.Name, err)
			}
			for _, object := range objects {
				if object.LastModified.IsZero() {
					targetPlan.Skipped++
					continue
				}
				if object.LastModified.After(plan.Cutoff) {
					continue
				}
				live, malformed := s.objectLive(plan, prefix, category, object.Key)
				if malformed {
					targetPlan.Skipped++
					continue
				}
				if live {
					continue
				}
				targetPlan.Objects = append(targetPlan.Objects, object)
				targetPlan.Bytes += object.Size
			}
		}
		sort.Slice(targetPlan.Objects, func(i, j int) bool { return targetPlan.Objects[i].Key < targetPlan.Objects[j].Key })
		plan.Targets = append(plan.Targets, targetPlan)
	}
	return nil
}

func (s *Service) objectLive(plan *Plan, prefix, category, key string) (live, malformed bool) {
	switch category {
	case "tags/":
		if !strings.HasSuffix(key, ".json") {
			return false, true
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, prefix+category), ".json")
		slash := strings.LastIndex(name, "/")
		if slash < 0 {
			return false, true
		}
		repo, tag := name[:slash], name[slash+1:]
		if !origin.IsRepositoryAllowed(s.Prefixes, repo) || !origin.IsTagAllowed(tag) {
			return false, true
		}
		return plan.liveTags[repo+"/"+tag], false
	case "manifests/sha256/":
		hexPart := strings.TrimSuffix(strings.TrimPrefix(key, prefix+category), ".type")
		digest := "sha256:" + hexPart
		if _, err := sync.DigestHex(digest); err != nil {
			return false, true
		}
		return plan.liveManifests[digest], false
	case "sha256/":
		digest := "sha256:" + strings.TrimPrefix(key, prefix+category)
		if _, err := sync.DigestHex(digest); err != nil {
			return false, true
		}
		return plan.liveBlobs[digest], false
	default:
		return false, true
	}
}
