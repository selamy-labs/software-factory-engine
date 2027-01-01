package board

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const snapshotName = "operating/board-snapshot"

// Board serves one persisted projection and runs only bounded observation passes.
type Board struct {
	config           *factoryv1.BoardConfig
	state            store.Store
	api              API
	mu               sync.RWMutex
	snapshot         *factoryv1.BoardSnapshot
	generation       int64
	persistenceError string
}

// New restores persisted evidence. Invalid existing evidence is never replaced silently.
func New(ctx context.Context, cfg *factoryv1.BoardConfig, state store.Store, api API) (*Board, error) {
	if cfg == nil || state == nil || api == nil {
		return nil, errors.New("board: dependencies required")
	}
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	snapshot := &factoryv1.BoardSnapshot{}
	data, generation, err := state.Get(ctx, snapshotName)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err == nil && proto.Unmarshal(data, snapshot) != nil {
		return nil, errors.New("board: invalid persisted snapshot")
	}
	return &Board{config: cfg, state: state, api: api, snapshot: snapshot, generation: generation}, nil
}

// Refresh preserves source evidence on collection failures and persists with CAS.
func (b *Board) Refresh(ctx context.Context, now time.Time) error {
	b.mu.RLock()
	previous := proto.Clone(b.snapshot).(*factoryv1.BoardSnapshot)
	b.mu.RUnlock()
	collectCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	snapshot := Collect(collectCtx, b.config, previous, b.api, now)
	data, err := proto.Marshal(snapshot)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	persistCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	generation, err := b.state.Put(persistCtx, snapshotName, data, b.generation)
	if err != nil {
		b.persistenceError = "Snapshot persistence unavailable"
		return err
	}
	b.snapshot, b.generation, b.persistenceError = snapshot, generation, ""
	return nil
}

// Run observes sources until cancellation without scheduling work.
func (b *Board) Run(ctx context.Context) {
	ticker := time.NewTicker(b.config.GetCollectionInterval().AsDuration())
	defer ticker.Stop()
	for {
		_ = b.Refresh(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type card struct{ Key, Title, URL, Status, Worker string }
type column struct {
	Name  string
	Cards []card
}
type page struct {
	Refresh     int32
	Mode, Error string
	Sources     []*factoryv1.BoardSource
	Columns     []column
}

// Inspect returns the Core-owned projection without exposing durable storage.
func (b *Board) Inspect(ctx context.Context, now time.Time) *factoryv1.BoardView {
	b.mu.RLock()
	snapshot := proto.Clone(b.snapshot).(*factoryv1.BoardSnapshot)
	failure := b.persistenceError
	b.mu.RUnlock()
	view := project(b.config, snapshot, now)
	result := &factoryv1.BoardView{Mode: b.mode(ctx), Error: failure, RefreshInterval: b.config.GetRefreshInterval()}
	result.Sources = view.Sources
	for _, col := range view.Columns {
		column := &factoryv1.BoardColumn{Title: col.Name}
		for _, card := range col.Cards {
			column.Cards = append(column.Cards, &factoryv1.BoardCard{Key: card.Key, Title: card.Title, Url: card.URL, Status: card.Status, WorkerStatus: card.Worker})
		}
		result.Columns = append(result.Columns, column)
	}
	return result
}

func (b *Board) mode(ctx context.Context) string {
	data, _, err := b.state.Get(ctx, "operating/control")
	control := &factoryv1.OperatingControl{}
	if err != nil || proto.Unmarshal(data, control) != nil {
		return "PAUSED — control unavailable"
	}
	if control.GetMode() != factoryv1.OperatingControl_MODE_RELEASED {
		return "PAUSED"
	}
	return "RELEASED — board remains read-only"
}

func project(cfg *factoryv1.BoardConfig, snapshot *factoryv1.BoardSnapshot, now time.Time) page {
	result := page{Refresh: int32(cfg.GetRefreshInterval().AsDuration() / time.Second), Columns: []column{{Name: "Up next"}, {Name: "Building"}, {Name: "Review / CI"}, {Name: "Done today"}}}
	location, _ := time.LoadLocation(cfg.GetTimeZone())
	freshness := cfg.GetCollectionInterval().AsDuration() * 2
	sources := map[string]*factoryv1.RepositoryObservation{}
	for _, source := range snapshot.GetRepositories() {
		sources[source.GetRepository()] = source
	}
	for _, repo := range cfg.GetRepositories() {
		source := sources[repo.GetRepository()]
		result.Sources = append(result.Sources, &factoryv1.BoardSource{Repository: repo.GetRepository(), Status: sourceStatus(repo.GetRepository(), source, now, freshness)})
		appendCards(&result, source, snapshot, now, location, freshness)
	}
	if snapshot.GetWorkerError() != "" {
		result.Sources = append(result.Sources, &factoryv1.BoardSource{Repository: "Workers", Status: "Unavailable; retained evidence is stale"})
	}
	if snapshot.GetWorkers() == nil && snapshot.GetWorkerError() == "" {
		result.Sources = append(result.Sources, &factoryv1.BoardSource{Repository: "Workers", Status: "Unavailable — no observation"})
	}
	return result
}

func sourceStatus(name string, source *factoryv1.RepositoryObservation, now time.Time, age time.Duration) string {
	if source == nil {
		return name + ": unavailable — no observation"
	}
	if source.GetError() != "" {
		return name + ": stale — refresh unavailable or incomplete"
	}
	if !fresh(source.GetObservationTime(), now, age) {
		return name + ": stale or invalid observation time"
	}
	return name + ": observed " + source.GetObservationTime().AsTime().UTC().Format(time.RFC3339)
}

func fresh(ts *timestamppb.Timestamp, now time.Time, age time.Duration) bool {
	return ts != nil && ts.CheckValid() == nil && !ts.AsTime().After(now) && now.Sub(ts.AsTime()) <= age
}

func appendCards(view *page, source *factoryv1.RepositoryObservation, snapshot *factoryv1.BoardSnapshot, now time.Time, location *time.Location, age time.Duration) {
	seen := map[string]bool{}
	for _, item := range source.GetItems() {
		if item.GetKey() == "" || seen[item.GetKey()] {
			continue
		}
		seen[item.GetKey()] = true
		entry, index := projectCard(item, source, snapshot, now, location, age)
		view.Columns[index].Cards = append(view.Columns[index].Cards, entry)
	}
}

func assignedWorker(snapshot *factoryv1.BoardSnapshot, repository string, issue int64, now time.Time, age time.Duration) string {
	if issue < 1 {
		return ""
	}
	for _, w := range snapshot.GetWorkers().GetWorkers() {
		if w.GetRepository() != repository || w.GetIssueNumber() != issue {
			continue
		}
		if snapshot.GetWorkerError() != "" || !fresh(w.GetHeartbeatTime(), now, age) {
			return w.GetWorkerId() + " (stale heartbeat)"
		}
		return fmt.Sprintf("%s: %s", w.GetWorkerId(), w.GetStatus())
	}
	return ""
}

func doneToday(item *factoryv1.BoardItem, now time.Time, location *time.Location) bool {
	if !item.GetMerged() || !item.GetMainBound() || !item.GetRequiredChecksSucceeded() || !shaPattern.MatchString(item.GetMergeSha()) || !shaPattern.MatchString(item.GetMainSha()) {
		return false
	}
	ts := item.GetMergeTime()
	if ts == nil || ts.CheckValid() != nil || ts.AsTime().After(now) {
		return false
	}
	return ts.AsTime().In(location).Format("2006-01-02") == now.In(location).Format("2006-01-02")
}

// SafeLink permits only direct HTTPS GitHub URLs belonging to repository.
func SafeLink(raw, repository string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "github.com" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	if !strings.HasPrefix(parsed.Path, "/"+repository+"/") {
		return ""
	}
	return parsed.String()
}

func projectCard(item *factoryv1.BoardItem, source *factoryv1.RepositoryObservation, snapshot *factoryv1.BoardSnapshot, now time.Time, location *time.Location, age time.Duration) (card, int) {
	entry := card{Key: source.GetRepository() + "/" + item.GetKey(), Title: item.GetTitle(), URL: SafeLink(item.GetUrl(), source.GetRepository()), Status: item.GetStatus()}
	index := 0
	if item.GetPullRequestNumber() > 0 {
		index = 2
	}
	if worker := assignedWorker(snapshot, source.GetRepository(), item.GetIssueNumber(), now, age); worker != "" {
		entry.Worker = worker
		if index == 0 {
			index = 1
		}
	}
	if doneToday(item, now, location) {
		index = 3
		entry.Status = "Merged into main. Required checks passed."
	}
	if source.GetError() != "" || !fresh(source.GetObservationTime(), now, age) {
		entry.Status = "STALE — " + entry.Status
	}
	return entry, index
}
