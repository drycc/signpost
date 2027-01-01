package gc

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/origin"
)

func TestRegistryManifestsVerifiesDigestAndCachesToken(t *testing.T) {
	body := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	tokenCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"registry-token","expires_in":3600}`))
		default:
			if !strings.HasPrefix(r.URL.Path, "/v2/drycc/base/manifests/") {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("Authorization") != "Bearer registry-token" {
				t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", origin.MediaTypeOCIManifest)
			w.Header().Set("Docker-Content-Digest", digest)
			_, _ = w.Write(body)
		}
	}))
	defer server.Close()
	client := origin.New(func() config.Origin {
		return config.Origin{Registry: server.URL, TokenURL: server.URL + "/token"}
	}, server.Client())
	fetcher := NewRegistryManifests(client, nil)
	for i := 0; i < 2; i++ {
		manifest, err := fetcher.FetchManifest(context.Background(), "drycc/base", digest)
		if err != nil {
			t.Fatal(err)
		}
		if manifest.SchemaVersion != 2 {
			t.Errorf("manifest = %+v", manifest)
		}
	}
	if tokenCalls != 1 {
		t.Errorf("token calls = %d, want 1", tokenCalls)
	}

	wrongDigest := "sha256:" + strings.Repeat("a", 64)
	if _, err := fetcher.FetchManifest(context.Background(), "drycc/base", wrongDigest); err == nil {
		t.Fatal("manifest with mismatched digest accepted")
	}
}
