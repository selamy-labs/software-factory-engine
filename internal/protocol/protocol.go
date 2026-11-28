// Package protocol holds the pure item state machine of the factory.
//
// It has no I/O. Every transition is a function from (state, event) to a new
// state or an error, so the whole protocol can be property-tested against
// the invariants in specs/002-single-worker-batch-pilot/data-model.md.
package protocol

import (
	"errors"
	"fmt"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// MaxArtifactBytes is the maximum artifact payload returned by Core.
const MaxArtifactBytes = 8 << 20

// MaxArtifactRPCBytes includes room for protobuf fields and resource names.
const MaxArtifactRPCBytes = MaxArtifactBytes + (64 << 10)

// State is an item lifecycle state.
type State = factoryv1.Item_State

// Event is an observation that may move an item between states.
type Event int

// Events, in the order they appear in the protocol.
const (
	// EventClaimed: a controller pass won the claim CAS and created a job
	// (a work attempt from ADMITTED or REMEDIATING, a review attempt from
	// REVIEWING).
	EventClaimed Event = iota + 1
	// EventArtifactVerified: a work attempt ended with a verified artifact.
	EventArtifactVerified
	// EventAttemptFailed: an attempt ended without a usable result, or the
	// publisher rejected the artifact at P2.
	EventAttemptFailed
	// EventIntentWritten: the publisher wrote a pending intent (P3).
	EventIntentWritten
	// EventIntentCompleted: the branch head equals the intent's new commit.
	EventIntentCompleted
	// EventIntentSuperseded: the push was refused because the branch moved.
	EventIntentSuperseded
	// EventCISucceeded: protected CI concluded success on the head.
	EventCISucceeded
	// EventCIFailed: protected CI concluded failure on the head.
	EventCIFailed
	// EventReceiptClean: the review attempt's receipt for the head has no
	// remaining accept findings.
	EventReceiptClean
	// EventReceiptAccept: the review attempt's receipt for the head has
	// remaining accept findings.
	EventReceiptAccept
	// EventDeclinesCleared: operator declines removed every remaining accept
	// finding from the head's receipt while no work attempt ran.
	EventDeclinesCleared
	// EventFeedback: claimable feedback arrived at ready_sha while the PR
	// was ready (FR-015). Readiness is revoked and the item returns to
	// ADMITTED; the next work attempt builds on ready_sha, which is still
	// the branch head and the factory's own last publication. A head that
	// moved is EventBranchMoved, never this event: a work attempt renders
	// its parent from the factory's last COMPLETED intent and P2 requires
	// the branch head, so an attempt after an outside push could only fail.
	EventFeedback
	// EventApproved: a human approved the PR at the ready head.
	EventApproved
	// EventCapReached: an attempt cap, budget or bound was exhausted.
	EventCapReached
	// EventPRClosed: the item's pull request was closed without being
	// merged (the operator's non-merge exit). It parks the item from every
	// non-terminal state except RUNNING and PUBLISHING. REVIEW_RUNNING takes
	// it once its review attempt is terminal: a succeeded review stays in
	// REVIEW_RUNNING with the slot released, and the receipt is never
	// applied to a closed pull request, so without the edge the item would
	// stay there forever. The publisher refuses the event while the attempt
	// is live. RUNNING settles into ADMITTED, AWAITING_PUBLISH or PARKED,
	// and PUBLISHING (a push in flight) into PUBLISHED or PARKED; the item
	// parks from there on the next pass.
	EventPRClosed
	// EventOperatorParked: the operator parked the item (`factoryctl park`,
	// PARKED_REASON_OPERATOR), e.g. a READY item whose PR was merged outside
	// the factory, or any item the operator abandons. It has the same edges
	// as EventPRClosed; the command refuses it while the item's attempt is
	// live or it holds the slot.
	EventOperatorParked
	// EventBranchMoved: the branch head is not the commit the item stands
	// on (ready_sha in READY; the receipt's reviewed_sha in REVIEW_RUNNING
	// once the review attempt is terminal). Both equal the new_sha of the
	// item's latest COMPLETED intent, because a review renders on that head
	// and nothing is published from REVIEWING to READY, so the head moved
	// outside the factory. The item parks (EXTERNAL_BRANCH_MOVEMENT, as a
	// superseded intent does, F08) instead of returning to ADMITTED, where
	// every work attempt would be rendered on the factory's head, rejected
	// at P2 and paid for until the attempt cap.
	EventBranchMoved
)

const (
	firstEvent = EventClaimed
	lastEvent  = EventBranchMoved
)

// ErrInvalidTransition is returned for an event that is not allowed in the
// current state. Callers treat it as a protocol bug, never as retryable.
var ErrInvalidTransition = errors.New("protocol: invalid transition")

// transitions is the complete transition table. A pair absent from the table
// is invalid. The table is the executable form of the state diagram in
// data-model.md; protocol_test.go asserts the two agree row by row.
var transitions = map[State]map[Event]State{
	factoryv1.Item_STATE_ADMITTED: {
		EventClaimed:        factoryv1.Item_STATE_RUNNING,
		EventCapReached:     factoryv1.Item_STATE_PARKED,
		EventPRClosed:       factoryv1.Item_STATE_PARKED,
		EventOperatorParked: factoryv1.Item_STATE_PARKED,
	},
	factoryv1.Item_STATE_RUNNING: {
		EventArtifactVerified: factoryv1.Item_STATE_AWAITING_PUBLISH,
		EventAttemptFailed:    factoryv1.Item_STATE_ADMITTED,
		EventCapReached:       factoryv1.Item_STATE_PARKED,
	},
	factoryv1.Item_STATE_AWAITING_PUBLISH: {
		EventIntentWritten:  factoryv1.Item_STATE_PUBLISHING,
		EventAttemptFailed:  factoryv1.Item_STATE_ADMITTED, // publisher P2 rejected the artifact
		EventCapReached:     factoryv1.Item_STATE_PARKED,
		EventPRClosed:       factoryv1.Item_STATE_PARKED,
		EventOperatorParked: factoryv1.Item_STATE_PARKED,
	},
	factoryv1.Item_STATE_PUBLISHING: {
		EventIntentCompleted:  factoryv1.Item_STATE_PUBLISHED,
		EventIntentSuperseded: factoryv1.Item_STATE_PARKED,
	},
	factoryv1.Item_STATE_PUBLISHED: {
		EventCISucceeded:    factoryv1.Item_STATE_REVIEWING,
		EventCIFailed:       factoryv1.Item_STATE_ADMITTED,
		EventCapReached:     factoryv1.Item_STATE_PARKED,
		EventPRClosed:       factoryv1.Item_STATE_PARKED,
		EventOperatorParked: factoryv1.Item_STATE_PARKED,
	},
	factoryv1.Item_STATE_REVIEWING: {
		EventClaimed:        factoryv1.Item_STATE_REVIEW_RUNNING,
		EventCapReached:     factoryv1.Item_STATE_PARKED,
		EventPRClosed:       factoryv1.Item_STATE_PARKED,
		EventOperatorParked: factoryv1.Item_STATE_PARKED,
	},
	factoryv1.Item_STATE_REVIEW_RUNNING: {
		EventReceiptClean:   factoryv1.Item_STATE_READY,
		EventReceiptAccept:  factoryv1.Item_STATE_REMEDIATING,
		EventAttemptFailed:  factoryv1.Item_STATE_REVIEWING,
		EventCapReached:     factoryv1.Item_STATE_PARKED,
		EventPRClosed:       factoryv1.Item_STATE_PARKED, // only once the review attempt is terminal
		EventOperatorParked: factoryv1.Item_STATE_PARKED, // only once the review attempt is terminal
		EventBranchMoved:    factoryv1.Item_STATE_PARKED, // head moved off reviewed_sha; review attempt terminal
	},
	factoryv1.Item_STATE_REMEDIATING: {
		EventClaimed:         factoryv1.Item_STATE_RUNNING,
		EventDeclinesCleared: factoryv1.Item_STATE_READY,
		EventCapReached:      factoryv1.Item_STATE_PARKED,
		EventPRClosed:        factoryv1.Item_STATE_PARKED,
		EventOperatorParked:  factoryv1.Item_STATE_PARKED,
	},
	factoryv1.Item_STATE_READY: {
		EventFeedback:       factoryv1.Item_STATE_ADMITTED,
		EventApproved:       factoryv1.Item_STATE_MERGED,
		EventPRClosed:       factoryv1.Item_STATE_PARKED,
		EventOperatorParked: factoryv1.Item_STATE_PARKED,
		EventBranchMoved:    factoryv1.Item_STATE_PARKED, // head moved off ready_sha
	},
	factoryv1.Item_STATE_MERGED: {},
	factoryv1.Item_STATE_PARKED: {},
}

// Next returns the state an item moves to when event is observed in state.
func Next(state State, event Event) (State, error) {
	next, ok := transitions[state][event]
	if !ok {
		return state, fmt.Errorf("%w: %s on %s", ErrInvalidTransition, event, state)
	}
	return next, nil
}

// Allowed reports whether event is a transition out of state.
func Allowed(state State, event Event) bool {
	_, ok := transitions[state][event]
	return ok
}

// Known reports whether state is a state the protocol defines.
func Known(state State) bool {
	_, ok := transitions[state]
	return ok
}

// Terminal reports whether state is known and no event can move the item out
// of it without an operator.
func Terminal(state State) bool {
	return Known(state) && len(transitions[state]) == 0
}

// HoldsSlot reports whether an item in state holds the single worker slot.
func HoldsSlot(state State) bool {
	return state == factoryv1.Item_STATE_RUNNING || state == factoryv1.Item_STATE_REVIEW_RUNNING
}

// States returns every known state, in enum-value order.
func States() []State {
	states := make([]State, 0, len(transitions))
	for v := int32(0); v <= maxEnumValue(); v++ {
		if s := State(v); Known(s) {
			states = append(states, s)
		}
	}
	return states
}

func maxEnumValue() int32 {
	var maxValue int32
	for v := range factoryv1.Item_State_name {
		maxValue = max(maxValue, v)
	}
	return maxValue
}

// Events returns every event, in order.
func Events() []Event {
	events := make([]Event, 0, int(lastEvent))
	for e := firstEvent; e <= lastEvent; e++ {
		events = append(events, e)
	}
	return events
}

// String names the event.
func (e Event) String() string {
	names := [...]string{
		"", "claimed", "artifact_verified", "attempt_failed", "intent_written",
		"intent_completed", "intent_superseded", "ci_succeeded", "ci_failed",
		"receipt_clean", "receipt_accept", "declines_cleared", "feedback",
		"approved", "cap_reached", "pr_closed", "operator_parked", "branch_moved",
	}
	if int(e) <= 0 || int(e) >= len(names) {
		return fmt.Sprintf("event(%d)", int(e))
	}
	return names[e]
}
