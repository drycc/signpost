package gc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	stdsync "sync"
	"time"

	"github.com/drycc/signpost/internal/origin"
)

// RegistryManifests fetches and verifies public OCI manifests with cached
// repository tokens.
type RegistryManifests struct {
	client     *origin.Client
	credential *origin.Credential
	mu         stdsync.Mutex
	tokens     map[string]cachedToken
}

type cachedToken struct {
	value   string
	expires time.Time
}

// NewRegistryManifests builds a manifest fetcher over the origin client.
func NewRegistryManifests(client *origin.Client, credential *origin.Credential) *RegistryManifests {
	return &RegistryManifests{client: client, credential: credential, tokens: map[string]cachedToken{}}
}

// FetchManifest verifies the content digest before parsing the manifest.
func (f *RegistryManifests) FetchManifest(ctx context.Context, repo, digest string) (*origin.Manifest, error) {
	token, err := f.token(ctx, repo, false)
	if err != nil {
		return nil, err
	}
	body, _, headerDigest, err := f.client.FetchManifest(ctx, repo, digest, token)
	if err != nil {
		var status *origin.StatusError
		if !errors.As(err, &status) || status.Code != 401 {
			return nil, err
		}
		token, err = f.token(ctx, repo, true)
		if err != nil {
			return nil, err
		}
		body, _, headerDigest, err = f.client.FetchManifest(ctx, repo, digest, token)
		if err != nil {
			return nil, err
		}
	}
	actual := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	if actual != digest || (headerDigest != "" && headerDigest != digest) {
		return nil, fmt.Errorf("manifest %s@%s digest mismatch", repo, digest)
	}
	return origin.ParseManifest(body)
}

func (f *RegistryManifests) token(ctx context.Context, repo string, refresh bool) (string, error) {
	f.mu.Lock()
	if !refresh {
		if cached, ok := f.tokens[repo]; ok && time.Now().Add(30*time.Second).Before(cached.expires) {
			f.mu.Unlock()
			return cached.value, nil
		}
	}
	f.mu.Unlock()

	token, err := f.client.TokenWithExpiry(ctx, "repository:"+repo+":pull", f.credential)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	f.tokens[repo] = cachedToken{value: token.Value, expires: time.Now().Add(token.ExpiresIn)}
	f.mu.Unlock()
	return token.Value, nil
}
