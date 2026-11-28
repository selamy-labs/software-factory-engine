// Command factoryctl is the operator CLI of the pilot
// (specs/002-single-worker-batch-pilot/contracts/intake.md, *Who calls
// it*). `admit` builds an IntakeRequest from the flags, runs intake.Admit
// against the real state bucket and the GitHub reader, and prints the
// IntakeDecision as protojson. `park` is the operator's park of one item
// (contracts/publication.md, *Operator park*).
//
// Exit codes of admit: 0 admitted, 2 rejected (the decision is printed
// either way and recorded as `decisions/{item}`), 1 any error. Of park: 0
// parked, 2 refused (nothing written), 1 any error. GitHub is read as the
// `factory-reader` App (internal/github.Client); its private key comes
// from Secret Manager by reference (Application Default Credentials) or
// from a local file the operator holds, and is never printed.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/selamy-labs/software-factory-engine/cli"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	fix "github.com/selamy-labs/software-factory-engine/internal/fixture"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Exit codes.
const (
	exitAdmitted = 0
	exitError    = 1
	exitRejected = 2
)

// Defaults relative to the root of a checkout of this repository, which is
// where the operator runs the CLI (the jump box). Under `bazelisk run` the
// process runs in the runfiles tree, so paths are never read relative to
// the process's working directory: a default resolves against the
// checkout root (--checkout, else BUILD_WORKSPACE_DIRECTORY, else the
// working directory), and a relative path the operator passes resolves
// against the directory the command was typed in (BUILD_WORKING_DIRECTORY,
// else the working directory).
const (
	DefaultModelKeysPath = "infra/profiles/model-keys.json"
	DefaultSpecPath      = "specs/002-single-worker-batch-pilot/spec.md"
	DefaultTenantsPath   = "infra/profiles/tenants"
	DefaultLabel         = "factory"
	DefaultRequester     = "factoryctl"
)

// Environment `bazelisk run` sets for the binary it runs.
const (
	envWorkingDirectory   = "BUILD_WORKING_DIRECTORY"
	envWorkspaceDirectory = "BUILD_WORKSPACE_DIRECTORY"
)

// callTimeout bounds one command.
const callTimeout = 2 * time.Minute

// errUsage is a command-line mistake.
var errUsage = errors.New("factoryctl: usage")

// deps is what run needs beyond the command line and the environment.
type deps struct {
	newStore        func(ctx context.Context, bucket string) (store.Store, error)
	newReader       func(ctx context.Context, s admitSettings) (github.Reader, error)
	now             func() time.Time
	newItemID       func() string
	targetAllowlist map[string]runner.TargetRepoPolicy
}

func main() {
	os.Exit(run(os.Args[1:], func(k credentials.Key) string { return credentials.Getenv(k) }, os.Stdout, os.Stderr, deps{
		newStore:  func(ctx context.Context, bucket string) (store.Store, error) { return gcsStore(ctx, bucket) },
		newReader: readerFactory,
		now:       time.Now,
		newItemID: newItemID,
	}))
}

// gcsStore opens the state bucket with Application Default Credentials;
// opts let a test point the client elsewhere.
func gcsStore(ctx context.Context, bucket string, opts ...option.ClientOption) (store.Store, error) {
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("factoryctl: storage client: %w", err)
	}
	return store.NewGCS(client, bucket), nil
}

// admitSettings are the `admit` flags.
type admitSettings struct {
	Repository, Label, ModelKey, Requester string
	Issue                                  int64
	TotalUSD, PerAttemptUSD, CreditUSD     float64
	ModelKeysPath, SpecPath, StateBucket   string
	TargetAllowlistPath                    string
	// TenantsPath is the tenant policy directory of the checkout, the
	// policies the release bakes into the controller and publisher.
	TenantsPath string
	// Checkout is the root of the checkout; SpecPath must lie inside it,
	// and the item pins the spec by its path relative to it.
	Checkout string
	// ReaderAppID, ReaderKeySecret and ReaderKeyFile select the reader
	// App and where its private key is read from (exactly one source).
	ReaderAppID                    int64
	ReaderKeySecret, ReaderKeyFile string
}

// admitChecks are the flag refusals, in order.
var admitChecks = []struct {
	bad func(admitSettings) bool
	msg string
}{
	{func(s admitSettings) bool { return s.Repository == "" || s.Issue <= 0 || s.ModelKey == "" }, "--repository, --issue and --model-key are required"},
	{func(s admitSettings) bool { return s.StateBucket == "" }, "--state-bucket or FACTORY_STATE_BUCKET is required"},
	{func(s admitSettings) bool { return s.TotalUSD < 0 || s.PerAttemptUSD < 0 || s.CreditUSD < 0 }, "limits must not be negative"},
	{func(s admitSettings) bool { return s.ReaderAppID <= 0 }, "--reader-app-id or FACTORY_READER_APP_ID (a positive integer) is required"},
	{func(s admitSettings) bool { return (s.ReaderKeySecret == "") == (s.ReaderKeyFile == "") },
		"exactly one of --reader-app-key-secret (or FACTORY_READER_APP_KEY_SECRET) and --reader-app-key-file is required"},
}

func parseAdmit(args []string, getenv func(credentials.Key) string, stderr io.Writer) (admitSettings, error) {
	var s admitSettings
	fs := flag.NewFlagSet("factoryctl admit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&s.Repository, "repository", "", "target repository, owner/name (required)")
	fs.Int64Var(&s.Issue, "issue", 0, "issue number (required)")
	fs.StringVar(&s.Label, "label", DefaultLabel, "opt-in label the issue carries")
	fs.StringVar(&s.ModelKey, "model-key", "", "SecretReference of the model key, projects/.../secrets/... (required)")
	fs.Float64Var(&s.TotalUSD, "total-usd", 0, "item spend limit in USD (0: pilot default)")
	fs.Float64Var(&s.PerAttemptUSD, "per-attempt-usd", 0, "per-attempt reservation in USD (0: pilot default)")
	fs.Float64Var(&s.CreditUSD, "model-credit-usd", 0, "model child-key credit in USD (0: pilot default)")
	fs.StringVar(&s.Requester, "requester", DefaultRequester, "audit-trail requester; fixture:<name> selects the fixture worker")
	fs.StringVar(&s.TargetAllowlistPath, "target-allowlist", getenv(credentials.KeyFactoryTargetAllowlistPath), "operator target policy JSON file")
	fs.StringVar(&s.ModelKeysPath, "model-keys", DefaultModelKeysPath, "model-key allowlist file")
	fs.StringVar(&s.SpecPath, "spec", DefaultSpecPath, "pinned specification, a file inside the checkout")
	fs.StringVar(&s.TenantsPath, "tenants", DefaultTenantsPath, "tenant policy directory, {owner}.json")
	fs.StringVar(&s.Checkout, "checkout", getenv(credentials.KeyBuildWorkspaceDirectory),
		"root of the checkout (default BUILD_WORKSPACE_DIRECTORY, else the working directory)")
	fs.StringVar(&s.StateBucket, "state-bucket", getenv(credentials.KeyFactoryStateBucket), "state bucket (default FACTORY_STATE_BUCKET)")
	appID := fs.String("reader-app-id", getenv(credentials.KeyFactoryReaderAppID), "factory-reader GitHub App ID (default FACTORY_READER_APP_ID)")
	fs.StringVar(&s.ReaderKeySecret, "reader-app-key-secret", getenv(credentials.KeyFactoryReaderAppKeySecret),
		"SecretReference of the reader App private key, read with Application Default Credentials (default FACTORY_READER_APP_KEY_SECRET)")
	fs.StringVar(&s.ReaderKeyFile, "reader-app-key-file", "", "local PEM file holding the reader App private key, instead of the secret")
	if err := fs.Parse(args); err != nil {
		return s, fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() != 0 {
		return s, fmt.Errorf("%w: unexpected arguments %v", errUsage, fs.Args())
	}
	if s.ReaderKeyFile != "" && !explicitlySet(fs, "reader-app-key-secret") {
		// A key file the operator passes wins over the environment's secret.
		s.ReaderKeySecret = ""
	}
	s.ReaderAppID, _ = strconv.ParseInt(*appID, 10, 64)
	for _, check := range admitChecks {
		if check.bad(s) {
			return s, fmt.Errorf("%w: %s", errUsage, check.msg)
		}
	}
	resolvePaths(&s, fs, getenv(credentials.KeyBuildWorkingDirectory))
	return s, nil
}

// resolvePaths makes every path flag independent of the process's working
// directory (see the defaults above): the checkout root resolves against
// workDir, a defaulted path against the checkout root, and a path the
// operator passed against workDir. An empty workDir is the process's
// working directory, where the operator runs a built binary. Without
// --checkout and BUILD_WORKSPACE_DIRECTORY the checkout root is workDir
// itself, made absolute, as the flag's help says; left empty, every spec
// would be refused as outside it.
func resolvePaths(s *admitSettings, fs *flag.FlagSet, workDir string) {
	if s.Checkout == "" {
		s.Checkout = "."
	}
	s.Checkout = resolve(workDir, s.Checkout)
	s.TargetAllowlistPath = resolve(workDir, s.TargetAllowlistPath)
	for _, p := range []struct {
		flag string
		path *string
	}{
		{"model-keys", &s.ModelKeysPath}, {"spec", &s.SpecPath}, {"tenants", &s.TenantsPath}, {"reader-app-key-file", &s.ReaderKeyFile},
	} {
		base := s.Checkout
		if explicitlySet(fs, p.flag) {
			base = workDir
		}
		*p.path = resolve(base, *p.path)
	}
}

// resolve is path made absolute against base (an empty base is the
// working directory); an empty path stays empty.
func resolve(base, path string) string {
	switch {
	case path == "" || filepath.IsAbs(path):
		return path
	case base == "":
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
		return path
	}
	return filepath.Join(base, path)
}

// explicitlySet reports whether the flag was on the command line.
func explicitlySet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

const usage = "usage: factoryctl admit --repository owner/name --issue N --model-key projects/.../secrets/... [flags]\n" +
	"       factoryctl park --item items/<id> --reason <text> [--state-bucket <bucket>]"

func run(args []string, getenv func(credentials.Key) string, stdout, stderr io.Writer, d deps) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return exitError
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	switch args[0] {
	case "admit":
		return runAdmit(ctx, args[1:], getenv, stdout, stderr, d)
	case "park":
		return runPark(ctx, args[1:], getenv, stdout, stderr, d)
	case "submit", "status", "result":
		if err := cli.Run(ctx, args, stdout, stderr); err != nil {
			fmt.Fprintln(stderr, err)
			return exitError
		}
		return exitAdmitted
	}
	fmt.Fprintln(stderr, usage)
	return exitError
}

func runAdmit(ctx context.Context, args []string, getenv func(credentials.Key) string, stdout, stderr io.Writer, d deps) int {
	s, err := parseAdmit(args, getenv, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	decision, err := admit(ctx, s, d)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	out, err := protojson.MarshalOptions{Multiline: true}.Marshal(decision)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	fmt.Fprintln(stdout, string(out))
	if decision.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED {
		return exitRejected
	}
	return exitAdmitted
}

// admit builds the request, config and dependencies and runs intake.Admit.
func admit(ctx context.Context, s admitSettings, d deps) (*factoryv1.IntakeDecision, error) {
	cfg, specBytes, err := loadConfig(s)
	if err != nil {
		return nil, err
	}
	cfg.TargetAllowlist = d.targetAllowlist
	if cfg.TargetAllowlist == nil {
		cfg.TargetAllowlist, err = runner.LoadTargetAllowlist(s.TargetAllowlistPath)
		if err != nil {
			return nil, fmt.Errorf("factoryctl: %w", err)
		}
	}
	reader, err := d.newReader(ctx, s)
	if err != nil {
		return nil, err
	}
	st, err := d.newStore(ctx, s.StateBucket)
	if err != nil {
		return nil, err
	}
	if cfg.TargetEvidence == nil {
		if ev, ok := reader.(runner.TargetRepoEvidence); ok {
			cfg.TargetEvidence = ev
		}
	}
	decision, _, err := intake.Admit(ctx, request(s), cfg, intake.Deps{
		Reader: reader, Store: st, Now: d.now, NewItemID: d.newItemID, SpecBytes: specBytes,
		TenantDecided: publisher.DirPolicies{Dir: s.TenantsPath}.Decided,
	})
	if err != nil {
		return nil, fmt.Errorf("factoryctl: %w", err)
	}
	return decision, nil
}

// request renders the flags as the IntakeRequest; zero USD limits stay
// absent so intake fills the pilot defaults.
func request(s admitSettings) *factoryv1.IntakeRequest {
	req := &factoryv1.IntakeRequest{
		Repository: s.Repository, IssueNumber: s.Issue, Label: s.Label,
		ModelKey: &factoryv1.SecretReference{Secret: s.ModelKey}, Requester: s.Requester,
	}
	if s.TotalUSD > 0 || s.PerAttemptUSD > 0 || s.CreditUSD > 0 {
		req.Limits = &factoryv1.SpendLimits{
			TotalMicros: micros(s.TotalUSD), PerAttemptMicros: micros(s.PerAttemptUSD), ModelCreditMicros: micros(s.CreditUSD),
		}
	}
	return req
}

func micros(usd float64) int64 { return int64(usd*1e6 + 0.5) }

// modelKeysFile is infra/profiles/model-keys.json.
type modelKeysFile struct {
	Allowed []struct {
		Secret string `json:"secret"`
	} `json:"allowed"`
}

func loadModelKeys(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("factoryctl: model keys: %w", err)
	}
	var keys modelKeysFile
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, fmt.Errorf("factoryctl: model keys: %w", err)
	}
	var allowed []string
	for _, k := range keys.Allowed {
		allowed = append(allowed, k.Secret)
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("factoryctl: model keys: %s allows nothing", path)
	}
	return allowed, nil
}

func validateAdmittedConfigScope(s admitSettings, cfg intake.Config, specBytes []byte) error {
	isFixture := strings.HasPrefix(s.Requester, "fixture:")
	isDefaultSpec := path.Clean(cfg.SpecPath) == DefaultSpecPath
	if !isFixture && isDefaultSpec {
		return nil
	}
	prefixes, err := fix.ParseAllowedScopePrefixes(string(specBytes))
	if err != nil || len(prefixes) == 0 {
		return fmt.Errorf("factoryctl: spec %s: %w", s.SpecPath, fix.ErrScopeMissing)
	}
	if isFixture && !fix.InScope(fix.EvidencePath, prefixes) {
		return fmt.Errorf("factoryctl: spec %s: fixture evidence path %s is not within spec Scope", s.SpecPath, fix.EvidencePath)
	}
	return nil
}

// loadConfig reads the model key allowlist and the pinned spec
// and checks that the tenant policy directory can be read. The spec's
// path relative to the checkout root becomes the item's spec_path, a
// label for humans and job requests, never the path the operator typed; a
// spec outside the checkout is refused. Nothing reads the spec at that
// path again: intake stores the bytes read here as items/{id}/spec.md
// (create-only, hashed by spec_sha256) and the controller delivers that
// stored copy to every attempt. The bytes are the operator's working tree
// as it is, committed or not. factoryctl does not refuse a spec that
// differs from the checkout's HEAD: it has no git dependency, HEAD is not
// the default branch either, and the digest already pins exactly what
// every attempt receives; an operator who wants a committed spec admits
// from a clean checkout. A missing or unreadable tenants directory is a
// configuration error, not an undecided tenant: nothing is read from
// GitHub and no decision is recorded.
func loadConfig(s admitSettings) (intake.Config, []byte, error) {
	cfg := intake.DefaultConfig()
	cfg.OptInLabel = s.Label
	if s.SpecPath != "" {
		rel, err := repoPath(s.Checkout, s.SpecPath)
		if err != nil {
			return cfg, nil, err
		}
		cfg.SpecPath = rel
	}
	if _, err := os.ReadDir(s.TenantsPath); err != nil {
		return cfg, nil, fmt.Errorf("factoryctl: tenants: %w", err)
	}
	allowedKeys, err := loadModelKeys(s.ModelKeysPath)
	if err != nil {
		return cfg, nil, err
	}
	cfg.AllowedModelKeys = allowedKeys
	if err := cfg.Validate(); err != nil {
		return cfg, nil, err
	}
	specBytes, err := os.ReadFile(s.SpecPath)
	if err != nil {
		return cfg, nil, fmt.Errorf("factoryctl: spec: %w", err)
	}
	if err := validateAdmittedConfigScope(s, cfg, specBytes); err != nil {
		return cfg, nil, err
	}
	return cfg, specBytes, nil
}

// repoPath is spec's slash-separated path relative to the checkout root,
// both with symbolic links resolved; a spec outside the checkout is an
// error.
func repoPath(checkout, spec string) (string, error) {
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return "", fmt.Errorf("factoryctl: checkout: %w", err)
	}
	file, err := filepath.EvalSymlinks(spec)
	if err != nil {
		return "", fmt.Errorf("factoryctl: spec: %w", err)
	}
	rel, err := filepath.Rel(root, file)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("factoryctl: spec %s is not inside the checkout %s", spec, checkout)
	}
	return filepath.ToSlash(rel), nil
}

// newItemID is a fresh item ID, `item-<12 hex>`.
func newItemID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "item-" + hex.EncodeToString(b[:])
}
