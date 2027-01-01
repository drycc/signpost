package gc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/origin"
)

type fakeGitHub struct {
	packages     map[string][]Package
	versions     map[string][]Version
	listErr      error
	deleted      []int64
	getOverrides map[int64]*Version
}

func (f *fakeGitHub) ListPackages(context.Context, string) ([]Package, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.packages["drycc"], nil
}

func (f *fakeGitHub) ListVersions(_ context.Context, org, name string) ([]Version, error) {
	return append([]Version(nil), f.versions[org+"/"+name]...), nil
}

func (f *fakeGitHub) GetVersion(_ context.Context, org, name string, id int64) (*Version, error) {
	if override := f.getOverrides[id]; override != nil {
		copy := *override
		repo := org + "/" + name
		for i, version := range f.versions[repo] {
			if version.ID == id {
				f.versions[repo][i] = copy
				break
			}
		}
		return &copy, nil
	}
	for _, version := range f.versions[org+"/"+name] {
		if version.ID == id {
			copy := version
			return &copy, nil
		}
	}
	return nil, ErrVersionNotFound
}

func (f *fakeGitHub) DeleteVersion(_ context.Context, org, name string, id int64) error {
	f.deleted = append(f.deleted, id)
	repo := org + "/" + name
	versions := f.versions[repo]
	for i, version := range versions {
		if version.ID == id {
			f.versions[repo] = append(versions[:i], versions[i+1:]...)
			break
		}
	}
	return nil
}

type fakeManifests struct {
	manifests map[string]*origin.Manifest
	err       error
}

func (f *fakeManifests) FetchManifest(_ context.Context, repo, digest string) (*origin.Manifest, error) {
	if f.err != nil {
		return nil, f.err
	}
	manifest, ok := f.manifests[repo+"@"+digest]
	if !ok {
		return nil, errors.New("manifest not found: " + repo + "@" + digest)
	}
	return manifest, nil
}

func TestBuildPlanProtectsLiveUntaggedGraph(t *testing.T) {
	now := time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	recent := now.Add(-time.Hour)
	indexDigest := "sha256:" + strings.Repeat("a", 64)
	childDigest := "sha256:" + strings.Repeat("b", 64)
	orphanDigest := "sha256:" + strings.Repeat("c", 64)
	recentDigest := "sha256:" + strings.Repeat("d", 64)
	keepDigest := "sha256:" + strings.Repeat("e", 64)
	referrerDigest := "sha256:" + strings.Repeat("f", 64)
	outerReferrerDigest := "sha256:" + strings.Repeat("0", 64)
	sharedBlob := "sha256:" + strings.Repeat("1", 64)
	orphanBlob := "sha256:" + strings.Repeat("2", 64)
	recentBlob := "sha256:" + strings.Repeat("3", 64)
	keepBlob := "sha256:" + strings.Repeat("4", 64)
	signatureBlob := "sha256:" + strings.Repeat("5", 64)
	versions := []Version{
		{ID: 1, Org: "drycc", Package: "base", Digest: indexDigest, Tags: []string{"latest"}, UpdatedAt: old},
		{ID: 2, Org: "drycc", Package: "base", Digest: childDigest, UpdatedAt: old},
		{ID: 3, Org: "drycc", Package: "base", Digest: orphanDigest, UpdatedAt: old},
		{ID: 4, Org: "drycc", Package: "base", Digest: recentDigest, UpdatedAt: recent},
		{ID: 5, Org: "drycc", Package: "base", Digest: keepDigest, UpdatedAt: old},
		{ID: 6, Org: "drycc", Package: "base", Digest: referrerDigest, UpdatedAt: old},
		{ID: 7, Org: "drycc", Package: "base", Digest: outerReferrerDigest, UpdatedAt: old},
	}
	manifests := map[string]*origin.Manifest{
		"drycc/base@" + indexDigest: {
			SchemaVersion: 2,
			MediaType:     origin.MediaTypeOCIIndex,
			Manifests:     []origin.Descriptor{{Digest: childDigest}},
		},
		"drycc/base@" + childDigest: {
			SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest,
			Config: &origin.Descriptor{Digest: sharedBlob},
		},
		"drycc/base@" + orphanDigest: {
			SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest,
			Config: &origin.Descriptor{Digest: orphanBlob},
		},
		"drycc/base@" + recentDigest: {
			SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest,
			Config: &origin.Descriptor{Digest: recentBlob},
		},
		"drycc/base@" + keepDigest: {
			SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest,
			Config: &origin.Descriptor{Digest: keepBlob},
		},
		"drycc/base@" + referrerDigest: {
			SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest,
			Subject: &origin.Descriptor{Digest: indexDigest},
			Config:  &origin.Descriptor{Digest: signatureBlob},
		},
		"drycc/base@" + outerReferrerDigest: {
			SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest,
			Subject: &origin.Descriptor{Digest: referrerDigest},
			Config:  &origin.Descriptor{Digest: signatureBlob},
		},
	}
	github := &fakeGitHub{
		packages: map[string][]Package{"drycc": {{Org: "drycc", Name: "base"}, {Org: "drycc", Name: "other"}}},
		versions: map[string][]Version{"drycc/base": versions, "drycc/other": {}},
	}
	service := &Service{
		GitHub: github, Manifests: &fakeManifests{manifests: manifests},
		Prefixes: []string{"drycc/"}, OlderThan: 7 * 24 * time.Hour,
		KeepDigests: []string{keepDigest}, Now: func() time.Time { return now },
	}

	plan, err := service.BuildPlan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.DeleteVersions) != 1 || plan.DeleteVersions[0].ID != 3 {
		t.Fatalf("delete versions = %+v", plan.DeleteVersions)
	}
	if plan.ProtectedUntagged != 5 || plan.TaggedVersions != 1 || plan.Versions != 7 {
		t.Errorf("counts = protected %d tagged %d total %d", plan.ProtectedUntagged, plan.TaggedVersions, plan.Versions)
	}
	for _, digest := range []string{sharedBlob, recentBlob, keepBlob, signatureBlob} {
		if !plan.liveBlobs[digest] {
			t.Errorf("live blob %s was not retained", digest)
		}
	}
	if plan.liveBlobs[orphanBlob] {
		t.Error("orphan blob became live")
	}
	if !plan.liveTags["drycc/base/latest"] {
		t.Error("latest tag missing from live set")
	}
	if len(github.deleted) != 0 {
		t.Errorf("planning deleted versions %v", github.deleted)
	}
}

func TestBuildPlanAbortsOnTaggedManifestError(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	github := &fakeGitHub{
		packages: map[string][]Package{"drycc": {{Org: "drycc", Name: "base"}}},
		versions: map[string][]Version{"drycc/base": {
			{ID: 1, Org: "drycc", Package: "base", Digest: digest, Tags: []string{"latest"}},
		}},
	}
	service := &Service{
		GitHub: github, Manifests: &fakeManifests{err: errors.New("registry unavailable")},
		Prefixes: []string{"drycc/"}, OlderThan: time.Hour,
	}
	plan, err := service.BuildPlan(context.Background())
	if err == nil || plan != nil {
		t.Fatalf("plan = %+v, error = %v", plan, err)
	}
}
