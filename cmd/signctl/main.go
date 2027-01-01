// Command signctl is the operator CLI: validate, explain, sync-status, restore.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/gc"
	"github.com/drycc/signpost/internal/obs"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/sync"
)

// version is set at build time by the release target.
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "validate":
		return runValidate(args[1:], stdout, stderr)
	case "explain":
		return runExplain(args[1:], stdout, stderr)
	case "sync-status":
		return runSyncStatus(args[1:], stdout, stderr)
	case "restore":
		return runRestore(args[1:], stdout, stderr)
	case "list-backup":
		return runListBackup(args[1:], stdout, stderr)
	case "backup-digest":
		return runBackupDigest(args[1:], stdout, stderr)
	case "gc":
		return runGC(args[1:], stdout, stderr)
	case "version", "--version", "-version":
		printf(stdout, "signctl %s\n", version)
		return 0
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		printf(stderr, "signctl: unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

// printf and println discard the write error: the process exit code is the
// only channel an operator reads.
func printf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func println(w io.Writer, args ...any) {
	_, _ = fmt.Fprintln(w, args...)
}

func usage(w io.Writer) {
	for _, line := range []string{
		"usage:",
		"  signctl validate <routing.yaml|sync.yaml>",
		"  signctl explain [-config <routing.yaml>] <ip> <repository>",
		"  signctl sync-status [-config <sync.yaml>] <digest>",
		"  signctl restore [-config <sync.yaml>] --to <registry> [--repo-prefix <prefix>] [--dry-run]",
		"  signctl list-backup [-config <sync.yaml>] [--repo-prefix <prefix>]",
		"  signctl backup-digest [-config <sync.yaml>] <repo:tag>",
		"  signctl gc [-config <sync.yaml>] [--older-than 168h] [--keep-digest <digest>]... [--report <path>] [--apply]",
	} {
		println(w, line)
	}
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		println(stderr, "usage: signctl validate <routing.yaml|sync.yaml>")
		return 2
	}
	path := args[0]
	data, err := os.ReadFile(path)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	if isSyncConfig(data) {
		s, err := config.ParseSync(data)
		if err != nil {
			printf(stderr, "%s: %v\n", path, err)
			return 1
		}
		printf(stdout, "%s: ok (sync, %d targets)\n", path, len(s.Targets))
		return 0
	}
	r, err := config.ParseRouting(data)
	if err != nil {
		printf(stderr, "%s: %v\n", path, err)
		return 1
	}
	defer func() { _ = r.Close() }()
	printf(stdout, "%s: ok (routing, %d rules, %d groups, %d mirrors)\n",
		path, len(r.Rules), len(r.Groups), len(r.Mirrors))
	return 0
}

// isSyncConfig distinguishes the two file kinds by their top-level keys.
func isSyncConfig(data []byte) bool {
	var top map[string]yaml.Node
	if err := yaml.Unmarshal(data, &top); err != nil {
		return false
	}
	_, ok := top["targets"]
	return ok
}

func runExplain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", defaultRoutingConfig(), "path to routing.yaml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		println(stderr, "usage: signctl explain [-config <routing.yaml>] <ip> <repository>")
		return 2
	}
	ip, err := netip.ParseAddr(fs.Arg(0))
	if err != nil {
		printf(stderr, "signctl: invalid client address %q: %v\n", fs.Arg(0), err)
		return 1
	}
	repo := fs.Arg(1)

	r, err := config.LoadRouting(*path)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	defer func() { _ = r.Close() }()

	country, _, countryOK := r.Country(ip)
	asn, asnOK := r.ASN(ip)
	group, ruleID := r.Match(context.Background(), ip, repo)

	members := []string{"origin"}
	selected := "origin"
	if group != "origin" {
		ordered := r.Members(group, ip.String())
		members = members[:0]
		for _, m := range ordered {
			members = append(members, m.Name)
		}
		members = append(members, "origin")
		selected = members[0]
		if len(ordered) == 0 {
			selected = "origin"
		}
	}

	printf(stdout, "client: %s\n", ip)
	printf(stdout, "country: %s\n", orUnknown(country, countryOK))
	printf(stdout, "asn: %s\n", orUnknownASN(asn, asnOK))
	printf(stdout, "repository: %s\n", repo)
	printf(stdout, "rule: %s\n", ruleID)
	printf(stdout, "group: %s\n", group)
	printf(stdout, "members: %s\n", strings.Join(members, ", "))
	printf(stdout, "selected: %s\n", selected)
	return 0
}

func runSyncStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sync-status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", defaultSyncConfig(), "path to sync.yaml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		println(stderr, "usage: signctl sync-status [-config <sync.yaml>] <digest>")
		return 2
	}
	digest := fs.Arg(0)
	cfg, err := config.LoadSync(*configPath)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	queue, err := sync.OpenQueueReadOnly(cfg.Queue.Path)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	defer func() { _ = queue.Close() }()

	jobs, err := queue.Status(context.Background(), digest)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	if len(jobs) == 0 {
		printf(stdout, "%s: no sync jobs\n", digest)
		return 0
	}
	for _, job := range jobs {
		printf(stdout, "%s\t%s\tattempts=%d\t%s\n", job.Target, job.Status, job.Attempts, job.LastError)
	}
	return 0
}

func runRestore(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", defaultSyncConfig(), "path to sync.yaml")
	to := fs.String("to", "", "target registry URL")
	repoPrefix := fs.String("repo-prefix", "", "only restore repositories under this prefix")
	dryRun := fs.Bool("dry-run", false, "print what would be restored without writing")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *to == "" {
		println(stderr, "signctl: restore requires --to <registry>")
		return 2
	}
	targets, err := loadTargets(*configPath, stderr)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	restore := &sync.Restore{
		Targets:  targets,
		Registry: *to,
		Prefix:   *repoPrefix,
		DryRun:   *dryRun,
		Log:      obs.NewLogger(stderr, slog.LevelInfo),
	}
	if err := restore.Run(context.Background()); err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	if !*dryRun {
		printf(stdout, "restored into %s\n", *to)
	}
	return 0
}

func runListBackup(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("list-backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", defaultSyncConfig(), "path to sync.yaml")
	repoPrefix := fs.String("repo-prefix", "", "only list repositories under this prefix")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	restore, err := newRestore(*configPath, *repoPrefix, stderr)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	tags, err := restore.ListTags(context.Background())
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	for _, tag := range tags {
		printf(stdout, "%s:%s\n", tag.Repo, tag.Tag)
	}
	return 0
}

func runBackupDigest(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backup-digest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", defaultSyncConfig(), "path to sync.yaml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		println(stderr, "usage: signctl backup-digest [-config <sync.yaml>] <repo:tag>")
		return 2
	}
	repo, tag, ok := strings.Cut(fs.Arg(0), ":")
	if !ok || repo == "" || tag == "" {
		printf(stderr, "signctl: %q is not repo:tag\n", fs.Arg(0))
		return 2
	}
	restore, err := newRestore(*configPath, "", stderr)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	digest, err := restore.Digest(context.Background(), repo, tag)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	println(stdout, digest)
	return 0
}

type digestFlags []string

func (d *digestFlags) String() string { return strings.Join(*d, ",") }

func (d *digestFlags) Set(value string) error {
	*d = append(*d, value)
	return nil
}

func runGC(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", defaultSyncConfig(), "path to sync.yaml")
	olderThan := fs.Duration("older-than", 7*24*time.Hour, "minimum age of untagged versions and mirror objects")
	reportPath := fs.String("report", "", "write the JSON deletion plan to this path")
	apply := fs.Bool("apply", false, "perform deletions (default is dry-run)")
	var keep digestFlags
	fs.Var(&keep, "keep-digest", "protect a sha256 digest; may be repeated")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		println(stderr, "usage: signctl gc [-config <sync.yaml>] [--older-than 168h] [--keep-digest <digest>]... [--report <path>] [--apply]")
		return 2
	}
	if *olderThan <= 0 {
		println(stderr, "signctl: --older-than must be positive")
		return 2
	}
	pat := os.Getenv("GHCR_PAT")
	if pat == "" {
		println(stderr, "signctl: GHCR_PAT is required (read:packages; delete:packages with --apply)")
		return 2
	}
	cfg, err := config.LoadSync(*configPath)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	originURL, err := url.Parse(cfg.Origin.Registry)
	if err != nil || originURL.Hostname() != "ghcr.io" {
		println(stderr, "signctl: gc supports only a ghcr.io origin")
		return 1
	}
	github, err := gc.NewGitHubClient("https://api.github.com", pat, nil)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	originConfig := func() config.Origin {
		return config.Origin{
			Registry: cfg.Origin.Registry, TokenURL: cfg.Origin.TokenURL,
			AllowedRepositoryPrefixes: cfg.Origin.AllowedRepositoryPrefixes,
			HeaderTimeout:             cfg.Origin.HeaderTimeout,
		}
	}
	originClient := origin.New(originConfig, &http.Client{Transport: origin.Transport(cfg.Origin.HeaderTimeout)})
	stores, err := loadTargets(*configPath, stderr)
	if err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	names := make([]string, 0, len(cfg.Targets))
	for name := range cfg.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	targets := make([]gc.Target, 0, len(names))
	for i, name := range names {
		targets = append(targets, gc.Target{Name: name, Store: stores[i]})
	}
	var report io.Writer
	var reportFile *os.File
	if *reportPath != "" {
		reportFile, err = os.OpenFile(*reportPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			printf(stderr, "signctl: %v\n", err)
			return 1
		}
		report = reportFile
		defer func() { _ = reportFile.Close() }()
	}
	service := &gc.Service{
		GitHub: github, Manifests: gc.NewRegistryManifests(originClient, gcCredential()), Targets: targets,
		Prefixes: cfg.Origin.AllowedRepositoryPrefixes, OlderThan: *olderThan, KeepDigests: keep,
	}
	if err := service.Run(context.Background(), *apply, stdout, report); err != nil {
		printf(stderr, "signctl: %v\n", err)
		return 1
	}
	return 0
}

func gcCredential() *origin.Credential {
	username := os.Getenv("GHCR_USERNAME")
	if username == "" {
		return nil
	}
	return &origin.Credential{Username: username, Password: os.Getenv("GHCR_PAT")}
}

func newRestore(configPath, repoPrefix string, stderr io.Writer) (*sync.Restore, error) {
	targets, err := loadTargets(configPath, stderr)
	if err != nil {
		return nil, err
	}
	return &sync.Restore{
		Targets: targets,
		Prefix:  repoPrefix,
		Log:     obs.NewLogger(stderr, slog.LevelInfo),
	}, nil
}

// loadTargets builds one reader per configured target, in file order.
func loadTargets(configPath string, stderr io.Writer) ([]*sync.S3Writer, error) {
	cfg, err := config.LoadSync(configPath)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(cfg.Targets))
	for name := range cfg.Targets {
		names = append(names, name)
	}
	sort.Strings(names)
	targets := make([]*sync.S3Writer, 0, len(names))
	for _, name := range names {
		target, err := sync.NewTarget(context.Background(), name, cfg.Targets[name])
		if err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no usable target in %s", configPath)
	}
	return targets, nil
}

func defaultRoutingConfig() string {
	if p := os.Getenv("ROUTING_CONFIG"); p != "" {
		return p
	}
	return "configs/routing.yaml"
}

func defaultSyncConfig() string {
	if p := os.Getenv("SYNC_CONFIG"); p != "" {
		return p
	}
	return "configs/sync.yaml"
}

func orUnknown(v string, ok bool) string {
	if !ok || v == "" {
		return "unknown"
	}
	return v
}

func orUnknownASN(v uint32, ok bool) string {
	if !ok || v == 0 {
		return "unknown"
	}
	return fmt.Sprint(v)
}
