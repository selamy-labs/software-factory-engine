package board

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type failedStore struct {
	store.Store
	read, write bool
}

func (s failedStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if s.read {
		return nil, 0, errors.New("read unavailable")
	}
	return s.Store.Get(ctx, name)
}
func (s failedStore) Put(ctx context.Context, name string, data []byte, generation int64) (int64, error) {
	if s.write {
		return 0, errors.New("write unavailable")
	}
	return s.Store.Put(ctx, name, data, generation)
}

func TestSnapshotRefusesCorruptionAndUnavailableStore(t *testing.T) {
	// Arrange
	cfg := testConfig(t)
	state := store.NewMemory()
	ctx := context.Background()
	if _, err := state.Put(ctx, snapshotName, []byte{0xff}, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	_, corrupt := New(ctx, cfg, state, &fakeAPI{})
	_, unavailable := New(ctx, cfg, failedStore{Store: state, read: true}, &fakeAPI{})
	_, missing := New(ctx, nil, state, &fakeAPI{})
	cfg.ListenAddress = "0.0.0.0:8787"
	_, invalid := New(ctx, cfg, state, &fakeAPI{})
	// Assert
	if corrupt == nil || unavailable == nil || missing == nil || invalid == nil {
		t.Fatalf("corrupt=%v unavailable=%v missing=%v invalid=%v", corrupt, unavailable, missing, invalid)
	}
}

func TestPersistenceFailureVisibleWithoutReplacingSnapshot(t *testing.T) {
	// Arrange
	cfg := testConfig(t)
	b, err := New(context.Background(), cfg, failedStore{Store: store.NewMemory(), write: true}, fixtureAPI{now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	// Act
	err = b.Refresh(context.Background(), time.Now())
	view := b.Inspect(context.Background(), time.Now())
	// Assert
	if err == nil || !strings.Contains(view.GetError(), "Snapshot persistence unavailable") || b.snapshot.GetCollectionTime() != nil {
		t.Fatal("failed persistence presented as current")
	}
}

func TestModesAreReadFromDurableControl(t *testing.T) {
	// Arrange
	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"missing", nil, "PAUSED — control unavailable"},
		{"malformed", []byte{0xff}, "PAUSED — control unavailable"},
	} {
		state := store.NewMemory()
		b, err := New(context.Background(), testConfig(t), state, &fakeAPI{})
		if err != nil {
			t.Fatal(err)
		}
		if tc.data != nil {
			if _, err := state.Put(context.Background(), "operating/control", tc.data, 0); err != nil {
				t.Fatal(err)
			}
		}
		if text := b.mode(context.Background()); text != tc.want {
			t.Fatalf("%s: mode=%q want=%q", tc.name, text, tc.want)
		}
	}
	state := store.NewMemory()
	b, err := New(context.Background(), testConfig(t), state, &fakeAPI{})
	if err != nil {
		t.Fatal(err)
	}
	modes := []factoryv1.OperatingControl_Mode{factoryv1.OperatingControl_MODE_PAUSED, factoryv1.OperatingControl_MODE_RELEASED, factoryv1.OperatingControl_MODE_UNSPECIFIED}
	var generation int64
	for _, mode := range modes {
		data, err := proto.Marshal(&factoryv1.OperatingControl{Mode: mode})
		if err != nil {
			t.Fatal(err)
		}
		generation, err = state.Put(context.Background(), "operating/control", data, generation)
		if err != nil {
			t.Fatal(err)
		}
		// Act
		text := b.mode(context.Background())
		// Assert
		if (mode == factoryv1.OperatingControl_MODE_RELEASED) != strings.HasPrefix(text, "RELEASED") {
			t.Fatalf("mode=%v text=%q", mode, text)
		}
	}
}

func TestObserverCancellation(t *testing.T) {
	b, err := New(context.Background(), testConfig(t), store.NewMemory(), fixtureAPI{now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("observer did not stop")
	}
}

func TestProjectionFreshnessWorkersAndSyntheticCapture(t *testing.T) {
	// Arrange
	now := time.Now()
	cfg := testConfig(t)
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.BoardItem{Key: "pull/2", Title: "Synthetic PR", Url: "https://github.com/fictional/project/pull/2", IssueNumber: 1, PullRequestNumber: 2, Status: "Required checks pending"}
	source := &factoryv1.RepositoryObservation{Repository: "fictional/project", ObservationTime: timestamppb.New(now.Add(-time.Hour)), Items: []*factoryv1.BoardItem{item}}
	snapshot := &factoryv1.BoardSnapshot{Repositories: []*factoryv1.RepositoryObservation{source}, Workers: &factoryv1.WorkerObservations{Workers: []*factoryv1.WorkerObservation{{WorkerId: "synthetic-worker", Repository: "fictional/project", IssueNumber: 1, HeartbeatTime: timestamppb.New(now.Add(-time.Hour)), Status: "testing"}}}}
	// Act
	page := project(cfg, snapshot, now)
	// Assert
	if len(page.Columns[2].Cards) != 1 || !strings.Contains(page.Columns[2].Cards[0].Status, "STALE") || !strings.Contains(page.Columns[2].Cards[0].Worker, "stale") {
		t.Fatalf("projection=%v", page)
	}

}

func TestWorkerProjectionAndLinkValidation(t *testing.T) {
	// Arrange
	now := time.Now()
	snapshot := &factoryv1.BoardSnapshot{Workers: &factoryv1.WorkerObservations{Workers: []*factoryv1.WorkerObservation{{WorkerId: "worker", Repository: "fictional/project", IssueNumber: 1, HeartbeatTime: timestamppb.New(now), Status: "running"}}}}
	// Act
	worker := assignedWorker(snapshot, "fictional/project", 1, now, time.Minute)
	absent := assignedWorker(snapshot, "fictional/project", 2, now, time.Minute)
	links := []string{"javascript:evil", "https://evil.invalid/fictional/project/issues/1", "https://user@github.com/fictional/project/issues/1", "https://github.com/other/project/issues/1", "https://github.com/fictional/project/issues/1?secret=x"}
	// Assert
	if worker != "worker: running" || absent != "" {
		t.Fatalf("worker=%q absent=%q", worker, absent)
	}
	for _, link := range links {
		if safeLink(link, "fictional/project") != "" {
			t.Fatalf("unapproved link accepted %q", link)
		}
	}
}

func TestCardKeysAreUniqueAcrossRepositories(t *testing.T) {
	// Arrange
	now := time.Now()
	cfg := testConfig(t)
	cfg.Repositories = append(cfg.Repositories, &factoryv1.BoardRepository{Repository: "fictional/second", MainBranch: "main", RequiredChecks: []string{"test"}})
	snapshot := &factoryv1.BoardSnapshot{}
	for _, repo := range cfg.Repositories {
		snapshot.Repositories = append(snapshot.Repositories, &factoryv1.RepositoryObservation{Repository: repo.GetRepository(), ObservationTime: timestamppb.New(now), Items: []*factoryv1.BoardItem{{Key: "issue/1", Title: "Synthetic"}}})
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	// Act
	view := project(cfg, snapshot, now)
	// Assert
	cards := view.Columns[0].Cards
	if len(cards) != 2 || cards[0].Key == cards[1].Key {
		t.Fatalf("colliding keys: %v", cards)
	}
	if len(view.Sources) != 3 || view.Sources[0].GetRepository() != "fictional/project" || view.Sources[1].GetRepository() != "fictional/second" || view.Sources[2].GetRepository() != "Workers" {
		t.Fatalf("missing distinct sources: %v", view.Sources)
	}
}

func TestCrossRepoDuplicatesAndFutureTimestampsDoNotOverstateReadiness(t *testing.T) {
	// Arrange
	now := time.Now().UTC()
	cfg := testConfig(t)
	cfg.Repositories = append(cfg.Repositories,
		&factoryv1.BoardRepository{Repository: "fictional/second", MainBranch: "main", RequiredChecks: []string{"test"}},
		&factoryv1.BoardRepository{Repository: "fictional/unavailable", MainBranch: "main", RequiredChecks: []string{"test"}},
	)
	const sha = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	future := timestamppb.New(now.Add(10 * time.Minute))
	fresh := timestamppb.New(now.Add(-15 * time.Second))
	snapshot := &factoryv1.BoardSnapshot{
		Repositories: []*factoryv1.RepositoryObservation{
			{
				Repository:      "fictional/project",
				ObservationTime: fresh,
				Items:           []*factoryv1.BoardItem{{Key: "issue/1", Title: "Healthy", IssueNumber: 1, Status: "Queued"}},
			},
			{
				Repository:      "fictional/second",
				ObservationTime: future,
				Items: []*factoryv1.BoardItem{
					{Key: "issue/2", Title: "First future entry", IssueNumber: 2, Status: "Assigned"},
					{Key: "issue/2", Title: "Duplicate key ignored", IssueNumber: 2, Status: "Duplicate"},
					{Key: "pull/3", Title: "Future merge claim", PullRequestNumber: 3, Merged: true, MainBound: true, RequiredChecksSucceeded: true, MergeSha: sha, MainSha: sha, MergeTime: future, Status: "Review"},
				},
			},
		},
		Workers: &factoryv1.WorkerObservations{
			Workers: []*factoryv1.WorkerObservation{
				{WorkerId: "worker-future", Repository: "fictional/second", IssueNumber: 2, HeartbeatTime: future, Status: "running"},
			},
		},
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}

	// Act
	view := project(cfg, snapshot, now)

	// Assert
	if len(view.Sources) != 3 ||
		!strings.Contains(view.Sources[0].GetStatus(), "observed") ||
		!strings.Contains(view.Sources[1].GetStatus(), "stale or invalid observation time") ||
		!strings.Contains(view.Sources[2].GetStatus(), "unavailable — no observation") {
		t.Fatalf("sources=%v", view.Sources)
	}
	if len(view.Columns[1].Cards) != 1 || !strings.Contains(view.Columns[1].Cards[0].Worker, "stale heartbeat") {
		t.Fatalf("expected deduplicated stale worker card in Building, got %+v", view.Columns[1].Cards)
	}
	if len(view.Columns[2].Cards) != 1 || len(view.Columns[3].Cards) != 0 {
		t.Fatalf("future merge should stay in Review / CI, got review=%+v done=%+v", view.Columns[2].Cards, view.Columns[3].Cards)
	}
}

type failingRepoAPI struct {
	failRepo string
	now      time.Time
}

func (f failingRepoAPI) Get(_ context.Context, route string, out any) error {
	if f.failRepo != "" && strings.Contains(route, f.failRepo) {
		return errors.New("simulated repo outage")
	}
	switch {
	case strings.Contains(route, "/issues?state=open"):
		return json.Unmarshal([]byte(`[{"number":10,"title":"Healthy refreshed issue","html_url":"https://github.com/fictional/project/issues/10"}]`), out)
	case strings.Contains(route, "/pulls?state=open"):
		return json.Unmarshal([]byte(`[]`), out)
	case strings.HasPrefix(route, "search/issues?"):
		return json.Unmarshal([]byte(`{"total_count":0,"items":[]}`), out)
	default:
		return errors.New("unexpected route")
	}
}

func TestSingleSourceFailurePreservesHealthySourceAcrossRefresh(t *testing.T) {
	// Arrange
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Repositories = append(cfg.Repositories, &factoryv1.BoardRepository{Repository: "fictional/second", MainBranch: "main", RequiredChecks: []string{"ci"}})
	state := store.NewMemory()
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	initial := &factoryv1.BoardSnapshot{
		CollectionTime: timestamppb.New(t0),
		Repositories: []*factoryv1.RepositoryObservation{
			{Repository: "fictional/project", ObservationTime: timestamppb.New(t0), Items: []*factoryv1.BoardItem{{Key: "issue/1", Title: "Prior healthy", IssueNumber: 1, Status: "Open"}}},
			{Repository: "fictional/second", ObservationTime: timestamppb.New(t0), Items: []*factoryv1.BoardItem{{Key: "issue/2", Title: "Prior second", IssueNumber: 2, Status: "Open"}}},
		},
	}
	raw, err := proto.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Put(ctx, snapshotName, raw, 0); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(30 * time.Second)
	b, err := New(ctx, cfg, state, failingRepoAPI{failRepo: "fictional/second", now: t1})
	if err != nil {
		t.Fatal(err)
	}

	// Act
	if err := b.Refresh(ctx, t1); err != nil {
		t.Fatal(err)
	}
	view := b.Inspect(ctx, t1)

	// Assert
	if len(view.GetSources()) != 2 ||
		!strings.Contains(view.GetSources()[0].GetStatus(), "fictional/project: observed") ||
		view.GetSources()[1].GetStatus() != "fictional/second: stale — refresh unavailable or incomplete" {
		t.Fatalf("sources=%v", view.GetSources())
	}
	cards := view.GetColumns()[0].GetCards()
	if len(cards) != 2 {
		t.Fatalf("expected 2 cards in Up next, got %+v", cards)
	}
	if cards[0].GetTitle() != "Healthy refreshed issue" || strings.HasPrefix(cards[0].GetStatus(), "STALE") {
		t.Fatalf("healthy card degraded: %+v", cards[0])
	}
	if cards[1].GetTitle() != "Prior second" || !strings.HasPrefix(cards[1].GetStatus(), "STALE — ") {
		t.Fatalf("failing source card not retained as stale: %+v", cards[1])
	}
}

func TestInspectControlMissingAndMalformedFailClosedWithPositiveControls(t *testing.T) {
	cfg := testConfig(t)
	now := time.Now().UTC()
	snapshot := &factoryv1.BoardSnapshot{
		CollectionTime: timestamppb.New(now),
		Repositories: []*factoryv1.RepositoryObservation{{
			Repository:      "fictional/project",
			ObservationTime: timestamppb.New(now),
			Items:           []*factoryv1.BoardItem{{Key: "issue/1", Title: "Observed item", IssueNumber: 1, Status: "Ready"}},
		}},
	}
	snapBytes, err := proto.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	pausedBytes, err := proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_PAUSED, Reason: "hold"})
	if err != nil {
		t.Fatal(err)
	}
	releasedBytes, err := proto.Marshal(&factoryv1.OperatingControl{Mode: factoryv1.OperatingControl_MODE_RELEASED, Reason: "release"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		control   []byte
		readError bool
		wantMode  string
	}{
		{name: "missing", wantMode: "PAUSED — control unavailable"},
		{name: "malformed", control: []byte{0xff}, wantMode: "PAUSED — control unavailable"},
		{name: "truncated", control: []byte{0x08}, wantMode: "PAUSED — control unavailable"},
		{name: "store_read_error", readError: true, wantMode: "PAUSED — control unavailable"},
		{name: "positive_paused", control: pausedBytes, wantMode: "PAUSED"},
		{name: "positive_released", control: releasedBytes, wantMode: "RELEASED — board remains read-only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			state := store.NewMemory()
			if _, err := state.Put(ctx, snapshotName, snapBytes, 0); err != nil {
				t.Fatal(err)
			}
			b, err := New(ctx, cfg, state, &fakeAPI{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.control != nil {
				if _, err := state.Put(ctx, "operating/control", tc.control, 0); err != nil {
					t.Fatal(err)
				}
			}
			if tc.readError {
				b.state = failedStore{Store: state, read: true}
			}
			view := b.Inspect(ctx, now)
			if view.GetMode() != tc.wantMode {
				t.Fatalf("mode=%q want=%q", view.GetMode(), tc.wantMode)
			}
			if len(view.GetColumns()) != 4 || len(view.GetColumns()[0].GetCards()) != 1 {
				t.Fatalf("expected read-only board columns preserved, got %+v", view.GetColumns())
			}
		})
	}
}
