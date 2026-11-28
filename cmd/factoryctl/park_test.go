package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const parkedItem = "items/item-park"

func putProto(t *testing.T, s store.Store, name string, m proto.Message) {
	t.Helper()
	data, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	_, gen, err := s.Get(context.Background(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), name, data, gen); err != nil {
		t.Fatal(err)
	}
}

func getItem(t *testing.T, s store.Store, name string) *factoryv1.Item {
	t.Helper()
	data, _, err := s.Get(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		t.Fatal(err)
	}
	return item
}

func parkArgs(extra ...string) []string {
	return append([]string{"park", "--item", parkedItem, "--reason", "merged outside the factory", "--state-bucket", "state"}, extra...)
}

func attempt(outcome factoryv1.Attempt_Outcome) *factoryv1.Attempt {
	return &factoryv1.Attempt{Epoch: 2, Kind: factoryv1.Attempt_KIND_REVIEW, Outcome: outcome}
}

// Round-3 S3: a READY item whose PR was merged outside the factory holds K
// and the active item; `factoryctl park` parks it PARKED_REASON_OPERATOR
// with the reason recorded and ready_sha cleared, and the next issue is
// admitted.
func TestParkFreesTheActiveItemAndK(t *testing.T) {
	// Arrange
	f := newFixture(t)
	putProto(t, f.store, parkedItem, &factoryv1.Item{
		Name: parkedItem, State: factoryv1.Item_STATE_READY, ReadySha: headSHA,
		Attempts: []*factoryv1.Attempt{attempt(factoryv1.Attempt_OUTCOME_SUCCEEDED)},
	})
	putProto(t, f.store, intake.PilotStateName, &factoryv1.PilotState{ActiveItem: parkedItem})
	var refusedOut bytes.Buffer
	if code := run(f.args(), noEnv, &refusedOut, io.Discard, f.deps()); code != exitRejected {
		t.Fatalf("admission while READY: code %d %s", code, refusedOut.String())
	}
	f.newItemID = "item-000000000002"
	var out, errOut bytes.Buffer

	// Act
	code := run(parkArgs(), noEnv, &out, &errOut, f.deps())
	admitted := run(f.args(), noEnv, io.Discard, io.Discard, f.deps())

	// Assert
	item := getItem(t, f.store, parkedItem)
	if code != exitParked || !strings.Contains(out.String(), "STATE_READY -> STATE_PARKED") || errOut.Len() != 0 {
		t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
	}
	if item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_OPERATOR ||
		item.GetParkedDetail() != "merged outside the factory" || item.GetReadySha() != "" || item.GetUpdateTime() == nil {
		t.Fatalf("parked item %v", item)
	}
	if admitted != exitAdmitted {
		t.Fatalf("admission after the park: code %d", admitted)
	}
}

// A REVIEW_RUNNING item whose review was recorded and whose slot was
// released (a review whose receipt can never apply) is parkable; it is not
// while its attempt is live or it still holds the slot.
func TestParkRefusesWhatTheControllerOrPublisherOwns(t *testing.T) {
	settled := []*factoryv1.Attempt{attempt(factoryv1.Attempt_OUTCOME_SUCCEEDED)}
	live := []*factoryv1.Attempt{attempt(factoryv1.Attempt_OUTCOME_UNSPECIFIED)}
	cases := map[string]struct {
		item  *factoryv1.Item
		slot  bool
		want  int
		state factoryv1.Item_State
	}{
		"settled review":         {&factoryv1.Item{State: factoryv1.Item_STATE_REVIEW_RUNNING, Attempts: settled}, false, exitParked, factoryv1.Item_STATE_PARKED},
		"settled review, slot":   {&factoryv1.Item{State: factoryv1.Item_STATE_REVIEW_RUNNING, Attempts: settled}, true, exitRefused, factoryv1.Item_STATE_REVIEW_RUNNING},
		"live review":            {&factoryv1.Item{State: factoryv1.Item_STATE_REVIEW_RUNNING, Attempts: live}, false, exitRefused, factoryv1.Item_STATE_REVIEW_RUNNING},
		"running":                {&factoryv1.Item{State: factoryv1.Item_STATE_RUNNING, Attempts: live}, false, exitRefused, factoryv1.Item_STATE_RUNNING},
		"slot state, no attempt": {&factoryv1.Item{State: factoryv1.Item_STATE_RUNNING}, false, exitRefused, factoryv1.Item_STATE_RUNNING},
		"publishing":             {&factoryv1.Item{State: factoryv1.Item_STATE_PUBLISHING, Attempts: settled}, false, exitRefused, factoryv1.Item_STATE_PUBLISHING},
		"merged":                 {&factoryv1.Item{State: factoryv1.Item_STATE_MERGED, Attempts: settled}, false, exitRefused, factoryv1.Item_STATE_MERGED},
		"parked":                 {&factoryv1.Item{State: factoryv1.Item_STATE_PARKED, Attempts: settled}, false, exitRefused, factoryv1.Item_STATE_PARKED},
		"admitted, no pilot":     {&factoryv1.Item{State: factoryv1.Item_STATE_ADMITTED}, false, exitParked, factoryv1.Item_STATE_PARKED},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			tc.item.Name = parkedItem
			putProto(t, f.store, parkedItem, tc.item)
			if tc.slot {
				putProto(t, f.store, intake.PilotStateName, &factoryv1.PilotState{
					ActiveItem: parkedItem, Slot: &factoryv1.PilotState_Slot{Item: parkedItem, Epoch: 2},
				})
			} else if name != "admitted, no pilot" {
				putProto(t, f.store, intake.PilotStateName, &factoryv1.PilotState{ActiveItem: parkedItem})
			}
			before := getItem(t, f.store, parkedItem)
			var errOut bytes.Buffer

			// Act
			code := run(parkArgs(), noEnv, io.Discard, &errOut, f.deps())

			// Assert
			after := getItem(t, f.store, parkedItem)
			if code != tc.want || after.GetState() != tc.state {
				t.Fatalf("code %d state %s, want %d %s; stderr %q", code, after.GetState(), tc.want, tc.state, errOut.String())
			}
			if code == exitRefused && !proto.Equal(before, after) {
				t.Fatalf("refused park wrote the item: %v", after)
			}
		})
	}
}

// casLoser changes the item between park's read and its write, as a
// controller or publisher pass would.
type casLoser struct {
	store.Store
	t *testing.T
}

func (c casLoser) Get(ctx context.Context, name string) ([]byte, int64, error) {
	data, gen, err := c.Store.Get(ctx, name)
	if name == parkedItem && err == nil {
		item := &factoryv1.Item{}
		if err := proto.Unmarshal(data, item); err != nil {
			c.t.Fatal(err)
		}
		item.State = factoryv1.Item_STATE_ADMITTED
		changed, _ := proto.Marshal(item)
		if _, err := c.Store.Put(ctx, name, changed, gen); err != nil {
			c.t.Fatal(err)
		}
	}
	return data, gen, err
}

func TestParkFailures(t *testing.T) {
	cases := map[string]struct {
		args    []string
		arrange func(f *fixture, d *deps)
		want    int
		stderr  string
	}{
		"no subcommand":     {[]string{}, nil, exitError, "usage"},
		"unknown":           {[]string{"resume"}, nil, exitError, "usage"},
		"no item":           {[]string{"park", "--reason", "r", "--state-bucket", "b"}, nil, exitError, "--item"},
		"item not a name":   {[]string{"park", "--item", "item-park", "--reason", "r", "--state-bucket", "b"}, nil, exitError, "--item"},
		"no reason":         {[]string{"park", "--item", parkedItem, "--state-bucket", "b"}, nil, exitError, "--reason"},
		"no bucket":         {[]string{"park", "--item", parkedItem, "--reason", "r"}, nil, exitError, "--state-bucket"},
		"extra arguments":   {parkArgs("extra"), nil, exitError, "unexpected"},
		"unknown flag":      {parkArgs("--force"), nil, exitError, "usage"},
		"store unavailable": {parkArgs(), func(_ *fixture, d *deps) { d.newStore = failingStore }, exitError, "boom"},
		"no such item":      {parkArgs(), nil, exitError, "not found"},
		"item undecodable": {parkArgs(), func(f *fixture, _ *deps) {
			_, _ = f.store.Put(context.Background(), parkedItem, []byte{0xff, 0xff}, 0)
		}, exitError, "decode"},
		"pilot undecodable": {parkArgs(), func(f *fixture, _ *deps) {
			putProto(f.t, f.store, parkedItem, &factoryv1.Item{Name: parkedItem, State: factoryv1.Item_STATE_READY})
			_, _ = f.store.Put(context.Background(), intake.PilotStateName, []byte{0xff, 0xff}, 0)
		}, exitError, "decode"},
		"item changed under the CAS": {parkArgs(), func(f *fixture, d *deps) {
			putProto(f.t, f.store, parkedItem, &factoryv1.Item{Name: parkedItem, State: factoryv1.Item_STATE_READY})
			d.newStore = func(context.Context, string) (store.Store, error) { return casLoser{f.store, f.t}, nil }
		}, exitRefused, "re-run"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			d := f.deps()
			if tc.arrange != nil {
				tc.arrange(f, &d)
			}
			var errOut bytes.Buffer

			// Act
			code := run(tc.args, noEnv, io.Discard, &errOut, d)

			// Assert
			if code != tc.want || !strings.Contains(errOut.String(), tc.stderr) {
				t.Fatalf("code %d stderr %q, want %d containing %q", code, errOut.String(), tc.want, tc.stderr)
			}
		})
	}
}

func TestParkReadsTheBucketFromTheEnvironment(t *testing.T) {
	// Arrange
	env := func(k credentials.Key) string {
		if k == credentials.KeyFactoryStateBucket {
			return "from-env"
		}
		return ""
	}

	// Act
	s, err := parsePark([]string{"--item", parkedItem, "--reason", "r"}, env, io.Discard)

	// Assert
	if err != nil || s.StateBucket != "from-env" {
		t.Fatalf("settings %+v err %v", s, err)
	}
}

func failingStore(context.Context, string) (store.Store, error) { return nil, errors.New("boom") }
