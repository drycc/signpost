package gc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubListsPackagesAndSlashNamedVersions(t *testing.T) {
	var packagePages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != "2022-11-28" {
			t.Errorf("API version = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.EscapedPath() {
		case "/orgs/drycc/packages":
			if got := r.URL.Query().Get("package_type"); got != "container" {
				t.Errorf("package_type = %q", got)
			}
			page := r.URL.Query().Get("page")
			packagePages = append(packagePages, page)
			if page == "1" {
				_, _ = io.WriteString(w, "[")
				for i := 0; i < 100; i++ {
					if i > 0 {
						_, _ = io.WriteString(w, ",")
					}
					_, _ = fmt.Fprintf(w, `{"name":"image-%03d"}`, i)
				}
				_, _ = io.WriteString(w, "]")
				return
			}
			_, _ = io.WriteString(w, `[{"name":"charts/common"}]`)
		case "/orgs/drycc/packages/container/charts%2Fcommon/versions":
			_, _ = io.WriteString(w, `[{
			  "id": 42,
			  "name": "sha256:`+strings.Repeat("a", 64)+`",
			  "created_at": "2026-12-01T00:00:00Z",
			  "updated_at": "2026-12-02T00:00:00Z",
			  "metadata": {"container": {"tags": ["v1", "latest"]}}
			}]`)
		default:
			t.Fatalf("unexpected path %q", r.URL.EscapedPath())
		}
	}))
	defer server.Close()

	client, err := NewGitHubClient(server.URL, "secret", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	packages, err := client.ListPackages(context.Background(), "drycc")
	if err != nil {
		t.Fatal(err)
	}
	if len(packages) != 101 || packages[100].Repository() != "drycc/charts/common" {
		t.Fatalf("packages = %d, last = %+v", len(packages), packages[len(packages)-1])
	}
	if len(packagePages) != 2 || packagePages[0] != "1" || packagePages[1] != "2" {
		t.Errorf("package pages = %v", packagePages)
	}

	versions, err := client.ListVersions(context.Background(), "drycc", "charts/common")
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions = %+v", versions)
	}
	v := versions[0]
	if v.ID != 42 || len(v.Tags) != 2 || v.Tags[0] != "v1" || v.Repository() != "drycc/charts/common" {
		t.Errorf("version = %+v", v)
	}
	if v.UpdatedAt.Format("2006-01-02") != "2026-12-02" || v.CreatedAt.Format("2006-01-02") != "2026-12-01" {
		t.Errorf("timestamps = %s %s", v.CreatedAt, v.UpdatedAt)
	}
}

func TestGitHubReadsAndDeletesVersion(t *testing.T) {
	var deleted bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.EscapedPath() {
		case "GET /orgs/drycc/packages/container/base/versions/42":
			_, _ = io.WriteString(w, `{
			  "id":42,"name":"sha256:`+strings.Repeat("b", 64)+`",
			  "created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-02T00:00:00Z",
			  "metadata":{"container":{"tags":[]}}
			}`)
		case "DELETE /orgs/drycc/packages/container/base/versions/42":
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
		}
	}))
	defer server.Close()
	client, err := NewGitHubClient(server.URL, "secret", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	version, err := client.GetVersion(context.Background(), "drycc", "base", 42)
	if err != nil {
		t.Fatal(err)
	}
	if version.Digest != "sha256:"+strings.Repeat("b", 64) || len(version.Tags) != 0 {
		t.Errorf("version = %+v", version)
	}
	if err := client.DeleteVersion(context.Background(), "drycc", "base", 42); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("DELETE was not sent")
	}
}
