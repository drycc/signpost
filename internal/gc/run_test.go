package gc

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/sync"
)

type fakeStore struct {
	prefix  string
	objects []sync.Object
	deleted [][]string
	listErr error
}

func (f *fakeStore) KeyPrefix() string { return f.prefix }

func (f *fakeStore) ListObjects(_ context.Context, prefix string) ([]sync.Object, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var objects []sync.Object
	for _, object := range f.objects {
		if strings.HasPrefix(object.Key, prefix) {
			objects = append(objects, object)
		}
	}
	return objects, nil
}

func (f *fakeStore) Delete(_ context.Context, keys []string) error {
	f.deleted = append(f.deleted, append([]string(nil), keys...))
	return nil
}

func TestDryRunPlansOnlyUnreferencedOldObjects(t *testing.T) {
	now := time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	live := "sha256:" + strings.Repeat("a", 64)
	orphan := "sha256:" + strings.Repeat("b", 64)
	recent := "sha256:" + strings.Repeat("c", 64)
	sharedBlob := "sha256:" + strings.Repeat("1", 64)
	orphanBlob := "sha256:" + strings.Repeat("2", 64)
	recentBlob := "sha256:" + strings.Repeat("3", 64)
	newBlob := "sha256:" + strings.Repeat("4", 64)
	unknownAgeBlob := "sha256:" + strings.Repeat("5", 64)
	github := &fakeGitHub{
		packages: map[string][]Package{"drycc": {{Org: "drycc", Name: "base"}, {Org: "drycc", Name: "old"}, {Org: "drycc", Name: "new"}}},
		versions: map[string][]Version{
			"drycc/base": {{ID: 1, Org: "drycc", Package: "base", Digest: live, Tags: []string{"latest"}, UpdatedAt: old}},
			"drycc/old":  {{ID: 2, Org: "drycc", Package: "old", Digest: orphan, UpdatedAt: old}},
			"drycc/new":  {{ID: 3, Org: "drycc", Package: "new", Digest: recent, UpdatedAt: now.Add(-time.Hour)}},
		},
	}
	manifests := &fakeManifests{manifests: map[string]*origin.Manifest{
		"drycc/base@" + live:  {SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest, Config: &origin.Descriptor{Digest: sharedBlob}},
		"drycc/old@" + orphan: {SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest, Config: &origin.Descriptor{Digest: orphanBlob}},
		"drycc/new@" + recent: {SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest, Config: &origin.Descriptor{Digest: recentBlob}},
	}}
	store := &fakeStore{objects: []sync.Object{
		{Key: "sha256/" + strings.TrimPrefix(sharedBlob, "sha256:"), Size: 10, LastModified: old},
		{Key: "sha256/" + strings.TrimPrefix(orphanBlob, "sha256:"), Size: 20, LastModified: old},
		{Key: "sha256/" + strings.TrimPrefix(recentBlob, "sha256:"), Size: 30, LastModified: old},
		{Key: "manifests/sha256/" + strings.TrimPrefix(live, "sha256:"), Size: 1, LastModified: old},
		{Key: "manifests/sha256/" + strings.TrimPrefix(orphan, "sha256:"), Size: 2, LastModified: old},
		{Key: "manifests/sha256/" + strings.TrimPrefix(orphan, "sha256:") + ".type", Size: 1, LastModified: old},
		{Key: "tags/drycc/base/latest.json", Size: 5, LastModified: old},
		{Key: "tags/drycc/old/removed.json", Size: 5, LastModified: old},
		{Key: "sha256/" + strings.TrimPrefix(newBlob, "sha256:"), Size: 40, LastModified: now},
		{Key: "sha256/" + strings.TrimPrefix(unknownAgeBlob, "sha256:"), Size: 50},
		{Key: "sha256/not-a-digest", Size: 60, LastModified: old},
	}}
	service := &Service{
		GitHub: github, Manifests: manifests, Targets: []Target{{Name: "oss", Store: store}},
		Prefixes: []string{"drycc/"}, OlderThan: 7 * 24 * time.Hour,
		Now: func() time.Time { return now },
	}

	if err := service.Run(context.Background(), false, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if len(github.deleted) != 0 || len(store.deleted) != 0 {
		t.Fatalf("dry-run deleted GHCR %v, S3 %v", github.deleted, store.deleted)
	}
	plan, err := service.BuildPlan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := service.addTargetPlans(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 1 || len(plan.Targets[0].Objects) != 4 {
		t.Fatalf("target plan = %+v", plan.Targets)
	}
	if plan.Targets[0].Bytes != 28 || plan.Targets[0].Skipped != 2 {
		t.Errorf("bytes = %d skipped = %d, want 28 and 2", plan.Targets[0].Bytes, plan.Targets[0].Skipped)
	}
	for _, object := range plan.Targets[0].Objects {
		if strings.Contains(object.Key, strings.TrimPrefix(sharedBlob, "sha256:")) ||
			strings.Contains(object.Key, strings.TrimPrefix(recentBlob, "sha256:")) {
			t.Errorf("live object selected: %+v", object)
		}
	}
}

func TestApplyRevalidatesVersionsAndRescansBeforeS3Delete(t *testing.T) {
	now := time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	becomesTagged := "sha256:" + strings.Repeat("a", 64)
	orphan := "sha256:" + strings.Repeat("b", 64)
	keptBlob := "sha256:" + strings.Repeat("1", 64)
	orphanBlob := "sha256:" + strings.Repeat("2", 64)
	versions := []Version{
		{ID: 2, Org: "drycc", Package: "base", Digest: becomesTagged, UpdatedAt: old},
		{ID: 3, Org: "drycc", Package: "base", Digest: orphan, UpdatedAt: old},
	}
	github := &fakeGitHub{
		packages: map[string][]Package{"drycc": {{Org: "drycc", Name: "base"}}},
		versions: map[string][]Version{"drycc/base": versions},
		getOverrides: map[int64]*Version{
			2: {ID: 2, Org: "drycc", Package: "base", Digest: becomesTagged, Tags: []string{"latest"}, UpdatedAt: now},
		},
	}
	store := &fakeStore{objects: []sync.Object{
		{Key: "sha256/" + strings.TrimPrefix(keptBlob, "sha256:"), Size: 10, LastModified: old},
		{Key: "sha256/" + strings.TrimPrefix(orphanBlob, "sha256:"), Size: 20, LastModified: old},
	}}
	service := &Service{
		GitHub: github,
		Manifests: &fakeManifests{manifests: map[string]*origin.Manifest{
			"drycc/base@" + becomesTagged: {SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest, Config: &origin.Descriptor{Digest: keptBlob}},
			"drycc/base@" + orphan:        {SchemaVersion: 2, MediaType: origin.MediaTypeOCIManifest, Config: &origin.Descriptor{Digest: orphanBlob}},
		}},
		Targets: []Target{{Name: "oss", Store: store}}, Prefixes: []string{"drycc/"},
		OlderThan: 7 * 24 * time.Hour, Now: func() time.Time { return now },
	}

	if err := service.Run(context.Background(), true, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if len(github.deleted) != 1 || github.deleted[0] != 3 {
		t.Fatalf("GHCR deletes = %v, want [3]", github.deleted)
	}
	if len(store.deleted) != 1 || len(store.deleted[0]) != 1 ||
		store.deleted[0][0] != "sha256/"+strings.TrimPrefix(orphanBlob, "sha256:") {
		t.Fatalf("S3 deletes = %v, want only orphan blob", store.deleted)
	}
}

func TestTargetListingErrorAbortsWithoutDelete(t *testing.T) {
	store := &fakeStore{listErr: errors.New("S3 unavailable")}
	service := &Service{
		GitHub: &fakeGitHub{}, Manifests: &fakeManifests{},
		Targets: []Target{{Name: "oss", Store: store}}, Prefixes: []string{"drycc/"}, OlderThan: time.Hour,
	}
	err := service.Run(context.Background(), true, io.Discard, nil)
	if err == nil || len(store.deleted) != 0 || len(service.GitHub.(*fakeGitHub).deleted) != 0 {
		t.Fatalf("error = %v, GitHub deletes = %v, S3 deletes = %v", err, service.GitHub.(*fakeGitHub).deleted, store.deleted)
	}
}
