// Package gc plans and executes reference-aware registry garbage collection.
package gc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Package is one GHCR container package.
type Package struct {
	Org  string `json:"org"`
	Name string `json:"name"`
}

// Repository returns the OCI repository path.
func (p Package) Repository() string { return p.Org + "/" + p.Name }

// Version is one GHCR package version and its current tags.
type Version struct {
	ID        int64     `json:"id"`
	Org       string    `json:"org"`
	Package   string    `json:"package"`
	Digest    string    `json:"digest"`
	Tags      []string  `json:"tags"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Repository returns the OCI repository path.
func (v Version) Repository() string { return v.Org + "/" + v.Package }

// ErrVersionNotFound means another actor already removed the package version.
var ErrVersionNotFound = errors.New("package version not found")

// GitHub is the package-management API needed by the collector.
type GitHub interface {
	ListPackages(ctx context.Context, org string) ([]Package, error)
	ListVersions(ctx context.Context, org, name string) ([]Version, error)
	GetVersion(ctx context.Context, org, name string, id int64) (*Version, error)
	DeleteVersion(ctx context.Context, org, name string, id int64) error
}

// GitHubAPI implements GitHub over the REST API.
type GitHubAPI struct {
	base  *url.URL
	token string
	http  *http.Client
}

// NewGitHubClient builds a client for apiURL, normally https://api.github.com.
func NewGitHubClient(apiURL, token string, httpClient *http.Client) (*GitHubAPI, error) {
	base, err := url.Parse(strings.TrimRight(apiURL, "/") + "/")
	if err != nil {
		return nil, err
	}
	if base.Scheme != "https" && base.Scheme != "http" {
		return nil, fmt.Errorf("GitHub API URL must use HTTP(S)")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: time.Minute}
	}
	return &GitHubAPI{base: base, token: token, http: httpClient}, nil
}

type packageJSON struct {
	Name string `json:"name"`
}

type versionJSON struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Metadata  struct {
		Container struct {
			Tags []string `json:"tags"`
		} `json:"container"`
	} `json:"metadata"`
}

func (v versionJSON) version(org, name string) Version {
	return Version{
		ID: v.ID, Org: org, Package: name, Digest: v.Name,
		Tags: v.Metadata.Container.Tags, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt,
	}
}

// ListPackages lists container packages in one organization.
func (c *GitHubAPI) ListPackages(ctx context.Context, org string) ([]Package, error) {
	var packages []Package
	for page := 1; ; page++ {
		path := "orgs/" + url.PathEscape(org) + "/packages"
		query := url.Values{"package_type": {"container"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		body, err := c.do(ctx, http.MethodGet, path, query)
		if err != nil {
			return nil, err
		}
		var payload []packageJSON
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("decode packages for %s: %w", org, err)
		}
		for _, item := range payload {
			packages = append(packages, Package{Org: org, Name: item.Name})
		}
		if len(payload) < 100 {
			return packages, nil
		}
	}
}

// ListVersions lists all versions of one container package.
func (c *GitHubAPI) ListVersions(ctx context.Context, org, name string) ([]Version, error) {
	var versions []Version
	for page := 1; ; page++ {
		path := "orgs/" + url.PathEscape(org) + "/packages/container/" + url.PathEscape(name) + "/versions"
		query := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		body, err := c.do(ctx, http.MethodGet, path, query)
		if err != nil {
			return nil, err
		}
		var payload []versionJSON
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, fmt.Errorf("decode versions for %s/%s: %w", org, name, err)
		}
		for _, item := range payload {
			versions = append(versions, item.version(org, name))
		}
		if len(payload) < 100 {
			return versions, nil
		}
	}
}

// GetVersion reads the current state of one version before a destructive call.
func (c *GitHubAPI) GetVersion(ctx context.Context, org, name string, id int64) (*Version, error) {
	path := "orgs/" + url.PathEscape(org) + "/packages/container/" + url.PathEscape(name) +
		"/versions/" + strconv.FormatInt(id, 10)
	body, err := c.do(ctx, http.MethodGet, path, nil)
	if errors.Is(err, ErrVersionNotFound) {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	var payload versionJSON
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode version %d for %s/%s: %w", id, org, name, err)
	}
	version := payload.version(org, name)
	return &version, nil
}

// DeleteVersion deletes one package version. A concurrent deletion is success.
func (c *GitHubAPI) DeleteVersion(ctx context.Context, org, name string, id int64) error {
	path := "orgs/" + url.PathEscape(org) + "/packages/container/" + url.PathEscape(name) +
		"/versions/" + strconv.FormatInt(id, 10)
	_, err := c.do(ctx, http.MethodDelete, path, nil)
	if errors.Is(err, ErrVersionNotFound) {
		return nil
	}
	return err
}

func (c *GitHubAPI) do(ctx context.Context, method, path string, query url.Values) ([]byte, error) {
	target := c.base.JoinPath(path)
	if query != nil {
		target.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "signpost-gc")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrVersionNotFound
	}
	valid := resp.StatusCode == http.StatusOK || (method == http.MethodDelete && resp.StatusCode == http.StatusNoContent)
	if !valid {
		message := strings.TrimSpace(string(body))
		if len(message) > 4096 {
			message = message[:4096]
		}
		return nil, fmt.Errorf("GitHub API %s %s returned %d: %s", method, target.Path, resp.StatusCode, message)
	}
	return body, nil
}
