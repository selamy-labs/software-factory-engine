package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const (
	appKeySecret = "projects/example-factory/secrets/factory-publisher-app-key"
	itemName     = "items/item-000000000001"
	testRubric   = "| C01 | x | BLOCKER |\n"
)

func writeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// env is a complete runtime environment.
func env() map[string]string {
	return map[string]string{
		"FACTORY_STATE_BUCKET": "state", "FACTORY_ARTIFACTS_BUCKET": "artifacts", "FACTORY_RELEASE": "rev1",
		"FACTORY_PUBLISHER_APP_ID": "202", "FACTORY_PUBLISHER_APP_KEY_SECRET": appKeySecret,
	}
}

func getenv(m map[string]string) func(credentials.Key) string {
	return func(k credentials.Key) string { return m[k.String()] }
}

// logLines decodes the JSON log.
func logLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		lines = append(lines, m)
	}
	return lines
}

// lastLine is the final log line, which must carry pass_id and release.
func lastLine(t *testing.T, out string) map[string]any {
	t.Helper()
	lines := logLines(t, out)
	if len(lines) == 0 {
		t.Fatal("no log")
	}
	for _, l := range lines {
		if l["pass_id"] != "pass-1" || l["release"] != "rev1" {
			t.Fatalf("line without pass_id/release: %v", l)
		}
	}
	return lines[len(lines)-1]
}

// fakes is a publisher over in-memory ports with one tenant policy set.
type fakes struct {
	state    *store.Memory
	policies publisher.FakePolicies
	cfg      publisher.Config
}

func newFakes() *fakes {
	cfg := publisher.DefaultConfig()
	cfg.Rubric = publisher.PinRubric(RubricRepositoryPath, []byte(testRubric))
	return &fakes{state: store.NewMemory(), policies: publisher.FakePolicies{}, cfg: cfg}
}

func (f *fakes) deps() deps {
	return deps{
		wire: func(_ context.Context, _ settings, passID string, log *slog.Logger) (passer, error) {
			return &publisher.Publisher{
				State: f.state, Artifacts: store.NewMemory(), GitHub: github.NewFakePublisher(),
				Issues: publisher.FakeIssueFacts{}, Policies: f.policies, PassID: passID, Config: f.cfg,
				Now: func() time.Time { return time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC) },
				Log: func(format string, args ...any) { log.Info("publisher", "detail", format) },
			}, nil
		},
		newPassID: func() string { return "pass-1" },
		timeout:   time.Minute,
	}
}

func (f *fakes) put(t *testing.T, name string, m proto.Message) {
	t.Helper()
	data, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	_, gen, err := f.state.Get(context.Background(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := f.state.Put(context.Background(), name, data, gen); err != nil {
		t.Fatal(err)
	}
}

// Parsing.

func TestParseRequiresEveryRuntimeVariable(t *testing.T) {
	for _, v := range envVars {
		if !v.required {
			continue
		}
		name := v.key.String()
		t.Run(name, func(t *testing.T) {
			// Arrange
			e := env()
			delete(e, name)

			// Act
			_, err := parse(nil, getenv(e), io.Discard)

			// Assert
			if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), name) {
				t.Fatalf("want usage error naming %s, got %v", name, err)
			}
		})
	}
}

func TestParseDefaultsAndOverrides(t *testing.T) {
	// Arrange
	e := env()
	overridden := env()
	overridden["FACTORY_TENANTS_DIR"], overridden["FACTORY_RUBRIC_PATH"] = "/t", "/r.md"

	// Act
	s, err := parse(nil, getenv(e), io.Discard)
	o, oErr := parse(nil, getenv(overridden), io.Discard)

	// Assert
	switch {
	case err != nil || s.TenantsDir != DefaultTenantsDir || s.RubricPath != DefaultRubricPath:
		t.Fatalf("settings %+v err %v", s, err)
	case s.PublisherAppID != 202 || s.PublisherAppKeySecret != appKeySecret || s.StateBucket != "state" || s.Artifacts != "artifacts":
		t.Fatalf("settings %+v", s)
	case oErr != nil || o.TenantsDir != "/t" || o.RubricPath != "/r.md":
		t.Fatalf("overrides %+v err %v", o, oErr)
	}
}

func TestParseRefuses(t *testing.T) {
	cases := map[string]struct {
		args []string
		edit func(map[string]string)
	}{
		"unknown flag":      {[]string{"--bogus"}, func(map[string]string) {}},
		"positional":        {[]string{"extra"}, func(map[string]string) {}},
		"app id not number": {nil, func(e map[string]string) { e["FACTORY_PUBLISHER_APP_ID"] = "abc" }},
		"app id zero":       {nil, func(e map[string]string) { e["FACTORY_PUBLISHER_APP_ID"] = "0" }},
		"app id negative":   {nil, func(e map[string]string) { e["FACTORY_PUBLISHER_APP_ID"] = "-1" }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			e := env()
			tc.edit(e)

			// Act
			_, err := parse(tc.args, getenv(e), io.Discard)

			// Assert
			if !errors.Is(err, errUsage) {
				t.Fatalf("want errUsage, got %v", err)
			}
		})
	}
}

// run.

func TestRunUsageErrorExitsOne(t *testing.T) {
	// Arrange
	var out, errOut bytes.Buffer

	// Act
	code := run(nil, getenv(map[string]string{}), &out, &errOut, newFakes().deps())

	// Assert
	if code != exitError || out.Len() != 0 || !strings.Contains(errOut.String(), "FACTORY_STATE_BUCKET") {
		t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
	}
}

func TestRunWireFailureExitsOne(t *testing.T) {
	// Arrange
	d := newFakes().deps()
	d.wire = func(context.Context, settings, string, *slog.Logger) (passer, error) {
		return nil, errors.New("rubric missing")
	}
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env()), &out, io.Discard, d)

	// Assert
	line := lastLine(t, out.String())
	if code != exitError || line["msg"] != "wire" || line["error"] != "rubric missing" {
		t.Fatalf("code %d line %v", code, line)
	}
}

func TestRunWithNothingToDoExitsZero(t *testing.T) {
	// Arrange
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env()), &out, io.Discard, newFakes().deps())

	// Assert
	line := lastLine(t, out.String())
	if code != exitOK || line["msg"] != "pass complete" || line["item"] != "" {
		t.Fatalf("code %d line %v", code, line)
	}
}

func TestRunWhileAnotherPassHoldsTheLeaseExitsZero(t *testing.T) {
	// Arrange
	f := newFakes()
	f.put(t, publisher.PilotStateName, &factoryv1.PilotState{Lease: &factoryv1.PilotState_Lease{
		Holder: "other", ExpireTime: timestamppb.New(time.Date(2026, 10, 28, 12, 3, 0, 0, time.UTC)),
	}})
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env()), &out, io.Discard, f.deps())

	// Assert
	line := lastLine(t, out.String())
	if code != exitOK || !strings.Contains(line["msg"].(string), "lease held") {
		t.Fatalf("code %d line %v", code, line)
	}
}

func TestRunWithAnUndecidedPolicyLogsLoudlyAndExitsZero(t *testing.T) {
	// Arrange: an active item whose owner has no decided policy.
	f := newFakes()
	f.put(t, itemName, &factoryv1.Item{
		Name: itemName, State: factoryv1.Item_STATE_ADMITTED, Owner: factoryv1.Item_OWNER_FACTORY,
		Request: &factoryv1.IntakeRequest{Repository: "example-org/fixture", IssueNumber: 5},
	})
	f.put(t, publisher.PilotStateName, &factoryv1.PilotState{ActiveItem: itemName})
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env()), &out, io.Discard, f.deps())

	// Assert
	line := lastLine(t, out.String())
	switch {
	case code != exitOK:
		t.Fatalf("code %d", code)
	case line["level"] != "ERROR" || !strings.HasPrefix(line["msg"].(string), "POLICY UNDECIDED"):
		t.Fatalf("not loud: %v", line)
	case line["item"] != itemName:
		t.Fatalf("item not logged: %v", line)
	}
}

func TestRunWithoutARubricFailsExplicitly(t *testing.T) {
	// Arrange: the release binding left the rubric unset.
	f := newFakes()
	f.cfg.Rubric = publisher.Rubric{}
	var out bytes.Buffer

	// Act
	code := run(nil, getenv(env()), &out, io.Discard, f.deps())

	// Assert
	line := lastLine(t, out.String())
	if code != exitError || line["msg"] != "pass failed" || !strings.Contains(line["error"].(string), "Rubric") {
		t.Fatalf("code %d line %v", code, line)
	}
}

// failingPasser is a pass that fails after acting on an item.
type failingPasser struct{}

func (failingPasser) Pass(context.Context) (*publisher.Report, error) {
	return &publisher.Report{Held: true, Item: itemName, State: factoryv1.Item_STATE_PUBLISHING, Actions: []string{"intent written"}},
		errors.New("push refused")
}

// nilReportPasser fails before it has a report (an invalid dependency).
type nilReportPasser struct{}

func (nilReportPasser) Pass(context.Context) (*publisher.Report, error) {
	return nil, publisher.ErrInvalidDeps
}

func TestRunPassFailureExitsOneWithTheItem(t *testing.T) {
	for name, p := range map[string]passer{"after acting": failingPasser{}, "before a report": nilReportPasser{}} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			d := newFakes().deps()
			d.wire = func(context.Context, settings, string, *slog.Logger) (passer, error) { return p, nil }
			var out bytes.Buffer

			// Act
			code := run(nil, getenv(env()), &out, io.Discard, d)

			// Assert
			line := lastLine(t, out.String())
			if code != exitError || line["msg"] != "pass failed" || line["error"] == "" {
				t.Fatalf("code %d line %v", code, line)
			}
		})
	}
}

func TestPassIDsAreHexAndDistinct(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		n := rapid.IntRange(2, 8).Draw(rt, "n")
		seen := map[string]bool{}

		// Act
		for range n {
			seen[newPassID()] = true
		}

		// Assert
		if len(seen) != n {
			rt.Fatalf("collision among %d pass IDs", n)
		}
		for id := range seen {
			if len(id) != 16 || strings.Trim(id, "0123456789abcdef") != "" {
				rt.Fatalf("pass id %q is not 16 hex chars", id)
			}
		}
	})
}

// Wiring.

func localStorage(t *testing.T) []option.ClientOption {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	t.Cleanup(srv.Close)
	return []option.ClientOption{option.WithoutAuthentication(), option.WithEndpoint(srv.URL)}
}

func wiringSettings(t *testing.T) settings {
	t.Helper()
	return settings{
		StateBucket: "state", Artifacts: "artifacts", Release: "rev1",
		PublisherAppID: 202, PublisherAppKeySecret: appKeySecret,
		TenantsDir: t.TempDir(), RubricPath: writeFile(t, "rubric.md", []byte(testRubric)),
	}
}

func discard() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

func TestWireGCPBuildsAValidPublisherOverTheRealAdapters(t *testing.T) {
	// Arrange
	s := wiringSettings(t)

	// Act
	p, err := wireGCP(context.Background(), s, "pass-1", discard(), localStorage(t))

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	client, ok := p.GitHub.(*github.Client)
	issues, okIssues := p.Issues.(publisher.IssueSource)
	policies, okPolicies := p.Policies.(publisher.DirPolicies)
	switch {
	case !ok || client.App.ID != 202 || client.App.KeySecret != appKeySecret || client.GitBase != github.DefaultGitBase:
		t.Fatalf("client %+v", p.GitHub)
	case !okIssues || issues.Reader != client:
		t.Fatalf("issues %+v", p.Issues)
	case !okPolicies || policies.Dir != s.TenantsDir:
		t.Fatalf("policies %+v", p.Policies)
	case p.PassID != "pass-1" || p.Now == nil || p.State == nil || p.Artifacts == nil:
		t.Fatalf("publisher %+v", p)
	case p.Config.Validate() != nil:
		t.Fatalf("config: %v", p.Config.Validate())
	case p.Config.Rubric.Path != RubricRepositoryPath || p.Config.Rubric.SHA256 != publisher.PinRubric("", []byte(testRubric)).SHA256:
		t.Fatalf("rubric %+v", p.Config.Rubric)
	}
}

func TestWireGCPLogsThePublishersDecisions(t *testing.T) {
	// Arrange
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	p, err := wireGCP(context.Background(), wiringSettings(t), "pass-1", log, localStorage(t))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	p.Log("pass=%s took %d", "pass-1", 3)

	// Assert
	if line := logLines(t, out.String()); len(line) != 1 || line[0]["msg"] != "pass=pass-1 took 3" {
		t.Fatalf("log %v", line)
	}
}

func TestWireGCPRefuses(t *testing.T) {
	cases := map[string]struct {
		edit func(*testing.T, *settings) []option.ClientOption
		want string
	}{
		"rubric missing": {func(t *testing.T, s *settings) []option.ClientOption {
			s.RubricPath = filepath.Join(t.TempDir(), "nope")
			return localStorage(t)
		}, "rubric"},
		"rubric empty": {func(t *testing.T, s *settings) []option.ClientOption {
			s.RubricPath = writeFile(t, "empty.md", nil)
			return localStorage(t)
		}, "Rubric"},
		"tenants dir missing": {func(t *testing.T, s *settings) []option.ClientOption {
			s.TenantsDir = filepath.Join(t.TempDir(), "nope")
			return localStorage(t)
		}, "tenants dir"},
		"tenants dir is a file": {func(t *testing.T, s *settings) []option.ClientOption {
			s.TenantsDir = s.RubricPath
			return localStorage(t)
		}, "tenants dir"},
		// WithoutAuthentication and an API key together are refused as
		// "multiple credential options".
		"storage client": {func(*testing.T, *settings) []option.ClientOption {
			return []option.ClientOption{option.WithoutAuthentication(), option.WithAPIKey("k")}
		}, "storage client"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			s := wiringSettings(t)
			opts := tc.edit(t, &s)

			// Act
			_, err := wireGCP(context.Background(), s, "pass-1", discard(), opts)

			// Assert
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func pointAt(t *testing.T, v *string, value string) {
	t.Helper()
	old := *v
	*v = value
	t.Cleanup(func() { *v = old })
}

func TestWiredGitHubIsThePublisherAppWithItsKeyFromSecretManager(t *testing.T) {
	// Arrange: the metadata token reads the publisher App key; the API
	// resolves the repository's installation with the App JWT.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+strings.SplitN(r.Header.Get("Authorization"), ".", 2)[0])
		switch {
		case strings.HasSuffix(r.URL.Path, "/token"):
			_, _ = io.WriteString(w, `{"access_token":"ya29.pub"}`)
		case strings.HasSuffix(r.URL.Path, ":access"):
			_ = json.NewEncoder(w).Encode(map[string]any{"payload": map[string]string{"data": base64.StdEncoding.EncodeToString(pemKey)}})
		case strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = io.WriteString(w, `{"id":77}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	pointAt(t, &metadataBase, srv.URL)
	pointAt(t, &secretManagerBase, srv.URL)
	pointAt(t, &githubAPIBase, srv.URL)
	p, err := wireGCP(context.Background(), wiringSettings(t), "pass-1", discard(), localStorage(t))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	id, err := p.GitHub.(*github.Client).InstallationForRepository(context.Background(), "example-org", "fixture")

	// Assert
	want := []string{
		"GET /computeMetadata/v1/instance/service-accounts/default/token ",
		"GET /v1/" + appKeySecret + "/versions/latest:access Bearer ya29",
		"GET /repos/example-org/fixture/installation Bearer eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9",
	}
	if err != nil || id != 77 || strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("id %d err %v requests:\n%s", id, err, strings.Join(seen, "\n"))
	}
}
