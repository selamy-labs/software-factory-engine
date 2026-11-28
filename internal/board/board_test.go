package board

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func testConfig(t *testing.T) *factoryv1.BoardConfig {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	workers := filepath.Join(root, "workers.json")
	if err := os.WriteFile(workers, []byte(`{"workers":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	return &factoryv1.BoardConfig{StateDirectory: root, TimeZone: "UTC", WorkerSource: workers, Repositories: []*factoryv1.BoardRepository{{Repository: "fictional/project", MainBranch: "main", RequiredChecks: []string{"ci"}}}}
}

type fakeAPI struct {
	responses map[string]string
	calls     []string
}

func (f *fakeAPI) Get(_ context.Context, route string, out any) error {
	f.calls = append(f.calls, route)
	data, ok := f.responses[route]
	if !ok {
		return errors.New("offline")
	}
	return json.Unmarshal([]byte(data), out)
}

func TestConfigRejectsUnsafeSources(t *testing.T) {
	// Arrange
	cases := []struct {
		name   string
		change func(*factoryv1.BoardConfig)
	}{
		{"public listener", func(c *factoryv1.BoardConfig) { c.ListenAddress = "0.0.0.0:8787" }},
		{"fast collection", func(c *factoryv1.BoardConfig) { c.CollectionInterval = durationpb.New(time.Second) }},
		{"missing checks", func(c *factoryv1.BoardConfig) { c.Repositories[0].RequiredChecks = nil }},
		{"route injection", func(c *factoryv1.BoardConfig) { c.Repositories[0].Repository = "fictional/project?evil" }},
		{"duplicate source", func(c *factoryv1.BoardConfig) { c.Repositories = append(c.Repositories, c.Repositories[0]) }},
		{"bad timezone", func(c *factoryv1.BoardConfig) { c.TimeZone = "Invalid/Zone" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig(t)
			tc.change(c)
			// Act
			err := ValidateConfig(c)
			// Assert
			if err == nil {
				t.Fatal("unsafe config accepted")
			}
		})
	}
}

func TestPrivateConfigRejectsPublicModeSymlinkAndUnknownFields(t *testing.T) {
	// Arrange
	cfg := testConfig(t)
	path := filepath.Join(cfg.StateDirectory, "config.json")
	if err := os.WriteFile(path, []byte(`{"unknown":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	_, unknown := LoadConfig(path)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	_, public := ReadPrivate(path)
	link := filepath.Join(cfg.StateDirectory, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	_, linked := ReadPrivate(link)
	// Assert
	if unknown == nil || public == nil || linked == nil {
		t.Fatalf("unknown=%v public=%v linked=%v", unknown, public, linked)
	}
}

func TestDoneRequiresExactMergeProof(t *testing.T) {
	// Arrange
	now := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)
	valid := &factoryv1.BoardItem{Merged: true, MainBound: true, RequiredChecksSucceeded: true, MergeSha: strings.Repeat("a", 40), MainSha: strings.Repeat("b", 40), MergeTime: timestamppb.New(now.Add(-time.Hour))}
	cases := []struct {
		name   string
		change func(*factoryv1.BoardItem)
	}{
		{"unmerged green PR", func(i *factoryv1.BoardItem) { i.Merged = false }},
		{"missing ancestry", func(i *factoryv1.BoardItem) { i.MainBound = false }},
		{"failed checks", func(i *factoryv1.BoardItem) { i.RequiredChecksSucceeded = false }},
		{"future merge", func(i *factoryv1.BoardItem) { i.MergeTime = timestamppb.New(now.Add(time.Hour)) }},
		{"yesterday", func(i *factoryv1.BoardItem) { i.MergeTime = timestamppb.New(now.Add(-24 * time.Hour)) }},
		{"unbound revision", func(i *factoryv1.BoardItem) { i.MergeSha = "" }},
	}
	if !doneToday(valid, now, time.UTC) {
		t.Fatal("complete evidence refused")
	}
	valid.Status = "PR: merge/check evidence not established"
	source := &factoryv1.RepositoryObservation{ObservationTime: timestamppb.New(now)}
	entry, col := projectCard(valid, source, &factoryv1.BoardSnapshot{}, now, time.UTC, time.Minute)
	if col != 3 || entry.Status != "Merged into main. Required checks passed." {
		t.Fatalf("completed card shows column %d and status %q", col, entry.Status)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := proto.Clone(valid).(*factoryv1.BoardItem)
			tc.change(item)
			// Act
			done := doneToday(item, now, time.UTC)
			// Assert
			if done {
				t.Fatal("unproven work shown as complete")
			}
		})
	}
}

func TestFailureRetainsEvidenceAcrossRestart(t *testing.T) {
	// Arrange
	ctx := context.Background()
	cfg := testConfig(t)
	state := store.NewMemory()
	now := time.Now()
	old := &factoryv1.BoardSnapshot{Repositories: []*factoryv1.RepositoryObservation{{Repository: "fictional/project", ObservationTime: timestamppb.New(now.Add(-time.Minute)), Items: []*factoryv1.BoardItem{{Key: "issue/1", Title: "Retained", IssueNumber: 1}}}}}
	data, err := proto.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(ctx, snapshotName, data, 0); err != nil {
		t.Fatal(err)
	}
	b, err := New(ctx, cfg, state, &fakeAPI{})
	if err != nil {
		t.Fatal(err)
	}
	// Act
	if err := b.Refresh(ctx, now); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(ctx, cfg, state, &fakeAPI{})
	if err != nil {
		t.Fatal(err)
	}
	source := restarted.snapshot.GetRepositories()[0]
	// Assert
	if source.GetError() == "" || len(source.Items) != 1 || source.Items[0].Title != "Retained" || !proto.Equal(source.ObservationTime, old.Repositories[0].ObservationTime) {
		t.Fatalf("lost/stale evidence: %v", source)
	}
}

func TestRendererEscapesTextRejectsLinksAndDeduplicates(t *testing.T) {
	// Arrange
	ctx := context.Background()
	cfg := testConfig(t)
	state := store.NewMemory()
	b, err := New(ctx, cfg, state, &fakeAPI{})
	if err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.BoardItem{Key: "issue/1", Title: `<script>alert("x")</script>`, Url: "javascript:alert(1)", IssueNumber: 1}
	b.snapshot = &factoryv1.BoardSnapshot{Repositories: []*factoryv1.RepositoryObservation{{Repository: "fictional/project", ObservationTime: timestamppb.Now(), Items: []*factoryv1.BoardItem{item, item}}}}
	// Act
	view := b.Inspect(ctx, time.Now())
	cards := view.GetColumns()[0].GetCards()
	// Assert
	if len(cards) != 1 || cards[0].GetUrl() != "" || cards[0].GetTitle() != item.GetTitle() || !strings.HasPrefix(view.GetMode(), "PAUSED") {
		t.Fatalf("unsafe projection: %v", view)
	}

}

func TestRequiredChecksBindSHAAndRejectDuplicates(t *testing.T) {
	// Arrange
	sha := strings.Repeat("a", 40)
	route := "repos/fictional/project/commits/" + sha + "/check-runs?per_page=100&filter=latest"
	cases := []struct {
		name, body string
		want       bool
	}{
		{"success", `{"total_count":1,"check_runs":[{"name":"ci","head_sha":"` + sha + `","status":"completed","conclusion":"success"}]}`, true},
		{"wrong SHA", `{"total_count":1,"check_runs":[{"name":"ci","head_sha":"wrong","status":"completed","conclusion":"success"}]}`, false},
		{"missing", `{"total_count":0,"check_runs":[]}`, false},
		{"duplicate failure", `{"total_count":2,"check_runs":[{"name":"ci","head_sha":"` + sha + `","status":"completed","conclusion":"success"},{"name":"ci","head_sha":"` + sha + `","status":"completed","conclusion":"failure"}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeAPI{responses: map[string]string{route: tc.body}}
			// Act
			got, err := requiredChecks(context.Background(), api, "repos/fictional/project", sha, []string{"ci"})
			// Assert
			if err != nil || got != tc.want {
				t.Fatalf("got=%v err=%v", got, err)
			}
		})
	}
}

func TestFutureWorkerHeartbeatFailsClosed(t *testing.T) {
	// Arrange
	now := time.Now()
	cfg := testConfig(t)
	text := `{"workers":[{"workerId":"worker","repository":"fictional/project","issueNumber":"1","heartbeatTime":"` + now.Add(time.Hour).UTC().Format(time.RFC3339) + `"}]}`
	if err := os.WriteFile(cfg.WorkerSource, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	_, err := readWorkers(cfg, now)
	// Assert
	if err == nil {
		t.Fatal("future worker accepted")
	}
}

func TestPrivateConfigValidatesOwnedPathsAndDefaults(t *testing.T) {
	// Arrange
	cfg := testConfig(t)
	path := filepath.Join(cfg.StateDirectory, "configuration.json")
	body := `{"stateDirectory":"` + cfg.StateDirectory + `","workerSource":"` + cfg.WorkerSource + `","timeZone":"UTC","repositories":[{"repository":"fictional/project","mainBranch":"main","requiredChecks":["ci"]}]}`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	// Act
	loaded, err := LoadConfig(path)
	_, relative := ReadPrivate("relative.json")
	missing := PrivateDirectory(filepath.Join(cfg.StateDirectory, "absent"))
	// Assert
	if err != nil || loaded.GetRefreshInterval().AsDuration() != 60*time.Second || loaded.GetCollectionInterval().AsDuration() != 300*time.Second || loaded.GetListenAddress() != "127.0.0.1:8787" || relative == nil || missing == nil {
		t.Fatalf("config=%v err=%v relative=%v missing=%v", loaded, err, relative, missing)
	}
}

func TestPrivateSourceRejectsPublicDirectoryAndOversize(t *testing.T) {
	// Arrange
	cfg := testConfig(t)
	path := filepath.Join(cfg.StateDirectory, "large")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxSourceBytes + 1); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	// Act
	_, large := ReadPrivate(path)
	if err := os.Chmod(cfg.StateDirectory, 0755); err != nil {
		t.Fatal(err)
	}
	_, public := ReadPrivate(cfg.WorkerSource)
	// Assert
	if large == nil || public == nil {
		t.Fatalf("large=%v public=%v", large, public)
	}
}
