package protocol_test

import (
	"errors"
	"testing"

	"pgregory.net/rapid"

	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

type row struct {
	from  protocol.State
	event protocol.Event
	to    protocol.State
}

// expected is the state diagram of data-model.md, row by row. The test
// below asserts that the implementation admits exactly these pairs and no
// others, so a missing or extra transition in either place fails.
var expected = []row{
	{factoryv1.Item_STATE_ADMITTED, protocol.EventClaimed, factoryv1.Item_STATE_RUNNING},
	{factoryv1.Item_STATE_ADMITTED, protocol.EventCapReached, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_RUNNING, protocol.EventArtifactVerified, factoryv1.Item_STATE_AWAITING_PUBLISH},
	{factoryv1.Item_STATE_RUNNING, protocol.EventAttemptFailed, factoryv1.Item_STATE_ADMITTED},
	{factoryv1.Item_STATE_RUNNING, protocol.EventCapReached, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_AWAITING_PUBLISH, protocol.EventIntentWritten, factoryv1.Item_STATE_PUBLISHING},
	{factoryv1.Item_STATE_AWAITING_PUBLISH, protocol.EventAttemptFailed, factoryv1.Item_STATE_ADMITTED},
	{factoryv1.Item_STATE_AWAITING_PUBLISH, protocol.EventCapReached, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_PUBLISHING, protocol.EventIntentCompleted, factoryv1.Item_STATE_PUBLISHED},
	{factoryv1.Item_STATE_PUBLISHING, protocol.EventIntentSuperseded, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_PUBLISHED, protocol.EventCISucceeded, factoryv1.Item_STATE_REVIEWING},
	{factoryv1.Item_STATE_PUBLISHED, protocol.EventCIFailed, factoryv1.Item_STATE_ADMITTED},
	{factoryv1.Item_STATE_PUBLISHED, protocol.EventCapReached, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REVIEWING, protocol.EventClaimed, factoryv1.Item_STATE_REVIEW_RUNNING},
	{factoryv1.Item_STATE_REVIEWING, protocol.EventCapReached, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REVIEW_RUNNING, protocol.EventReceiptClean, factoryv1.Item_STATE_READY},
	{factoryv1.Item_STATE_REVIEW_RUNNING, protocol.EventReceiptAccept, factoryv1.Item_STATE_REMEDIATING},
	{factoryv1.Item_STATE_REVIEW_RUNNING, protocol.EventAttemptFailed, factoryv1.Item_STATE_REVIEWING},
	{factoryv1.Item_STATE_REVIEW_RUNNING, protocol.EventCapReached, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REMEDIATING, protocol.EventClaimed, factoryv1.Item_STATE_RUNNING},
	{factoryv1.Item_STATE_REMEDIATING, protocol.EventDeclinesCleared, factoryv1.Item_STATE_READY},
	{factoryv1.Item_STATE_REMEDIATING, protocol.EventCapReached, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_READY, protocol.EventFeedback, factoryv1.Item_STATE_ADMITTED},
	{factoryv1.Item_STATE_READY, protocol.EventApproved, factoryv1.Item_STATE_MERGED},
	{factoryv1.Item_STATE_ADMITTED, protocol.EventPRClosed, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_AWAITING_PUBLISH, protocol.EventPRClosed, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_PUBLISHED, protocol.EventPRClosed, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REVIEWING, protocol.EventPRClosed, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REVIEW_RUNNING, protocol.EventPRClosed, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REMEDIATING, protocol.EventPRClosed, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_READY, protocol.EventPRClosed, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_ADMITTED, protocol.EventOperatorParked, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_AWAITING_PUBLISH, protocol.EventOperatorParked, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_PUBLISHED, protocol.EventOperatorParked, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REVIEWING, protocol.EventOperatorParked, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REVIEW_RUNNING, protocol.EventOperatorParked, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REMEDIATING, protocol.EventOperatorParked, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_READY, protocol.EventOperatorParked, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_REVIEW_RUNNING, protocol.EventBranchMoved, factoryv1.Item_STATE_PARKED},
	{factoryv1.Item_STATE_READY, protocol.EventBranchMoved, factoryv1.Item_STATE_PARKED},
}

var allStates = []protocol.State{
	factoryv1.Item_STATE_ADMITTED, factoryv1.Item_STATE_RUNNING, factoryv1.Item_STATE_AWAITING_PUBLISH,
	factoryv1.Item_STATE_PUBLISHING, factoryv1.Item_STATE_PUBLISHED, factoryv1.Item_STATE_REVIEWING,
	factoryv1.Item_STATE_REVIEW_RUNNING, factoryv1.Item_STATE_REMEDIATING, factoryv1.Item_STATE_READY,
	factoryv1.Item_STATE_MERGED, factoryv1.Item_STATE_PARKED,
}

func lookup(from protocol.State, event protocol.Event) (protocol.State, bool) {
	for _, r := range expected {
		if r.from == from && r.event == event {
			return r.to, true
		}
	}
	return 0, false
}

// Exhaustive: every (state, event) pair, not a sample. An empty table, a
// table missing the publish path, or an extra edge all fail here.
func TestTableMatchesDataModelExactly(t *testing.T) {
	// Arrange
	var mismatches []string

	// Act
	for _, s := range allStates {
		for _, e := range protocol.Events() {
			got, err := protocol.Next(s, e)
			want, ok := lookup(s, e)
			switch {
			case ok && (err != nil || got != want):
				mismatches = append(mismatches, s.String()+"/"+e.String())
			case !ok && !errors.Is(err, protocol.ErrInvalidTransition):
				mismatches = append(mismatches, s.String()+"/"+e.String()+" (unexpected edge)")
			}
		}
	}

	// Assert
	if len(mismatches) != 0 {
		t.Fatalf("table differs from data-model.md: %v", mismatches)
	}
}

func TestStatesAreExactlyTheKnownStates(t *testing.T) {
	// Arrange
	want := map[protocol.State]bool{}
	for _, s := range allStates {
		want[s] = true
	}

	// Act
	got := protocol.States()

	// Assert
	if len(got) != len(want) || protocol.Known(factoryv1.Item_STATE_UNSPECIFIED) || protocol.Terminal(factoryv1.Item_STATE_UNSPECIFIED) {
		t.Fatalf("States() = %v; UNSPECIFIED known=%v", got, protocol.Known(factoryv1.Item_STATE_UNSPECIFIED))
	}
}

func TestMergedAndParkedAreTheOnlyTerminalStates(t *testing.T) {
	// Arrange
	wantTerminal := map[protocol.State]bool{factoryv1.Item_STATE_MERGED: true, factoryv1.Item_STATE_PARKED: true}

	// Act
	var wrong []protocol.State
	for _, s := range allStates {
		if protocol.Terminal(s) != wantTerminal[s] {
			wrong = append(wrong, s)
		}
	}

	// Assert
	if len(wrong) != 0 {
		t.Fatalf("terminal set wrong for %v", wrong)
	}
}

// reachable returns the set of states reachable from start without passing
// through any state in avoid.
func reachable(start protocol.State, avoid map[protocol.State]bool) map[protocol.State]bool {
	seen := map[protocol.State]bool{start: true}
	queue := []protocol.State{start}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		for _, e := range protocol.Events() {
			next, err := protocol.Next(s, e)
			if err != nil || avoid[next] || seen[next] {
				continue
			}
			seen[next] = true
			queue = append(queue, next)
		}
	}
	return seen
}

// Invariant I1 / I9 (reachability): READY and MERGED are unreachable from
// ADMITTED if the publication path is cut at PUBLISHED, and unreachable if
// it is cut at REVIEWING. A table that lets a work attempt or a fresh item
// reach READY fails this.
func TestReadyRequiresPublicationAndReview(t *testing.T) {
	// Arrange
	cuts := []protocol.State{factoryv1.Item_STATE_PUBLISHING, factoryv1.Item_STATE_PUBLISHED, factoryv1.Item_STATE_REVIEWING}

	// Act
	var leaks []string
	for _, cut := range cuts {
		r := reachable(factoryv1.Item_STATE_ADMITTED, map[protocol.State]bool{cut: true})
		if r[factoryv1.Item_STATE_READY] || r[factoryv1.Item_STATE_MERGED] {
			leaks = append(leaks, cut.String())
		}
	}

	// Assert
	if len(leaks) != 0 {
		t.Fatalf("READY/MERGED reachable without passing through %v", leaks)
	}
}

// Liveness: from every non-terminal state a terminal state is reachable, and
// MERGED is reachable from ADMITTED (the happy path exists).
func TestEveryStateCanFinish(t *testing.T) {
	// Arrange
	var stuck []protocol.State

	// Act
	for _, s := range allStates {
		r := reachable(s, nil)
		if !r[factoryv1.Item_STATE_MERGED] && !r[factoryv1.Item_STATE_PARKED] {
			stuck = append(stuck, s)
		}
	}
	happy := reachable(factoryv1.Item_STATE_ADMITTED, nil)[factoryv1.Item_STATE_MERGED]

	// Assert
	if len(stuck) != 0 || !happy {
		t.Fatalf("stuck states %v; happy path reachable=%v", stuck, happy)
	}
}

// Invariant I5 (one slot): the slot-holding states are entered only by a
// claim, and a claim always enters a slot-holding state.
func TestPropertySlotEnteredOnlyByClaim(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		state := rapid.SampledFrom(allStates).Draw(rt, "state")
		event := rapid.SampledFrom(protocol.Events()).Draw(rt, "event")

		// Act
		next, err := protocol.Next(state, event)

		// Assert
		if err != nil {
			return
		}
		entersSlot := protocol.HoldsSlot(next) && !protocol.HoldsSlot(state)
		if entersSlot != (event == protocol.EventClaimed) {
			rt.Fatalf("%s on %s: entersSlot=%v", event, state, entersSlot)
		}
	})
}

// Invariant I9 (readiness guards), as a property over the whole table.
func TestPropertyReadyAndMergedGuards(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		state := rapid.SampledFrom(allStates).Draw(rt, "state")
		event := rapid.SampledFrom(protocol.Events()).Draw(rt, "event")

		// Act
		next, err := protocol.Next(state, event)

		// Assert
		if err != nil {
			return
		}
		readyOK := next != factoryv1.Item_STATE_READY ||
			(state == factoryv1.Item_STATE_REVIEW_RUNNING && event == protocol.EventReceiptClean) ||
			(state == factoryv1.Item_STATE_REMEDIATING && event == protocol.EventDeclinesCleared)
		mergedOK := next != factoryv1.Item_STATE_MERGED ||
			(state == factoryv1.Item_STATE_READY && event == protocol.EventApproved)
		if !readyOK || !mergedOK {
			rt.Fatalf("%s on %s -> %s violates the readiness guard", event, state, next)
		}
	})
}

// Next never panics and never leaves the known state space, for any walk.
func TestPropertyWalkStaysInStateSpace(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		state := factoryv1.Item_STATE_ADMITTED
		steps := rapid.IntRange(1, 64).Draw(rt, "steps")

		// Act
		for range steps {
			event := rapid.SampledFrom(protocol.Events()).Draw(rt, "event")
			if next, err := protocol.Next(state, event); err == nil {
				state = next
			}
		}

		// Assert
		if !protocol.Known(state) {
			rt.Fatalf("walk left the state space: %v", state)
		}
	})
}

func TestEventStringNamesEveryEventAndRejectsOthers(t *testing.T) {
	// Arrange
	unknown := protocol.Event(99)

	// Act
	names := map[string]bool{}
	for _, e := range protocol.Events() {
		names[e.String()] = true
	}

	// Assert
	if len(names) != len(protocol.Events()) || names[""] || unknown.String() != "event(99)" {
		t.Fatalf("names=%v unknown=%q", names, unknown.String())
	}
}

// A pull request closed unmerged, and an operator park, park every
// non-terminal item except RUNNING and PUBLISHING, which settle into
// states that take the event; READY gets a non-merge exit, so a closed PR
// never holds K or the active item. REVIEW_RUNNING takes it too: a
// succeeded review stays there with the slot released (the publisher and
// factoryctl refuse the event while the attempt is live), and without the
// edge a closed PR would wedge it there.
func TestPRClosedParksEveryStateButRunningAndPublishing(t *testing.T) {
	// Arrange
	waits := map[protocol.State]bool{
		factoryv1.Item_STATE_RUNNING: true, factoryv1.Item_STATE_PUBLISHING: true,
	}

	// Act
	var wrong []string
	for _, s := range allStates {
		for _, e := range []protocol.Event{protocol.EventPRClosed, protocol.EventOperatorParked} {
			next, err := protocol.Next(s, e)
			parks := err == nil && next == factoryv1.Item_STATE_PARKED
			want := !protocol.Terminal(s) && !waits[s]
			if parks != want || protocol.Allowed(s, e) != want {
				wrong = append(wrong, e.String()+" on "+s.String())
			}
		}
	}

	// Assert
	if len(wrong) != 0 {
		t.Fatalf("pr_closed wrong for %v", wrong)
	}
}
