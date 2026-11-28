package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/intake"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// park exit codes: 0 parked; exitRefused when the item may not be parked
// now (terminal, attempt live, slot held, push in flight, or the item
// changed under the CAS), nothing written; 1 any error.
const (
	exitParked  = 0
	exitRefused = 2
)

// parkSettings are the `park` flags.
type parkSettings struct {
	Item, Reason, StateBucket string
}

var parkItemPattern = regexp.MustCompile(`^items/[a-z0-9-]{1,63}$`)

func parsePark(args []string, getenv func(credentials.Key) string, stderr io.Writer) (parkSettings, error) {
	var s parkSettings
	fs := flag.NewFlagSet("factoryctl park", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&s.Item, "item", "", "the item to park, items/<id> (required)")
	fs.StringVar(&s.Reason, "reason", "", "why the operator parks it, recorded as parked_detail (required)")
	fs.StringVar(&s.StateBucket, "state-bucket", getenv(credentials.KeyFactoryStateBucket), "state bucket (default FACTORY_STATE_BUCKET)")
	if err := fs.Parse(args); err != nil {
		return s, fmt.Errorf("%w: %v", errUsage, err)
	}
	switch {
	case fs.NArg() != 0:
		return s, fmt.Errorf("%w: unexpected arguments %v", errUsage, fs.Args())
	case !parkItemPattern.MatchString(s.Item):
		return s, fmt.Errorf("%w: --item must be items/<id>, got %q", errUsage, s.Item)
	case s.Reason == "":
		return s, fmt.Errorf("%w: --reason is required", errUsage)
	case s.StateBucket == "":
		return s, fmt.Errorf("%w: --state-bucket or FACTORY_STATE_BUCKET is required", errUsage)
	}
	return s, nil
}

// errParkRefused: the item may not be parked now.
var errParkRefused = errors.New("factoryctl: park refused")

func runPark(ctx context.Context, args []string, getenv func(credentials.Key) string, stdout, stderr io.Writer, d deps) int {
	s, err := parsePark(args, getenv, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	st, err := d.newStore(ctx, s.StateBucket)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	from, err := park(ctx, st, s, d.now)
	if errors.Is(err, errParkRefused) || errors.Is(err, store.ErrPreconditionFailed) {
		fmt.Fprintln(stderr, err)
		return exitRefused
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	fmt.Fprintf(stdout, "%s: %s -> %s (%s)\n", s.Item, from, factoryv1.Item_STATE_PARKED, factoryv1.ParkedReason_PARKED_REASON_OPERATOR)
	return exitParked
}

// park is the operator's park (contracts/publication.md, *Operator
// park*): it moves the item to PARKED with PARKED_REASON_OPERATOR through
// protocol.EventOperatorParked, by compare-and-swap on the generation it
// read, and clears ready_sha, so the item holds neither K nor the active
// item. It refuses a terminal item, one with a push in flight
// (PUBLISHING) or a live attempt (RUNNING, or REVIEW_RUNNING before the
// controller recorded the outcome), and one that holds the worker slot:
// those belong to the controller or the publisher until they settle. The
// item CAS is the fence against both: a claim that took the slot after
// the slot was read loses its item CAS and retires its epoch; a pass that
// wrote the item first makes this CAS fail (store.ErrPreconditionFailed),
// and the operator re-runs the command.
func park(ctx context.Context, st store.Store, s parkSettings, now func() time.Time) (factoryv1.Item_State, error) {
	data, gen, err := st.Get(ctx, s.Item)
	if err != nil {
		return 0, fmt.Errorf("factoryctl: read %s: %w", s.Item, err)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(data, item); err != nil {
		return 0, fmt.Errorf("factoryctl: decode %s: %w", s.Item, err)
	}
	from := item.GetState()
	if err := parkable(ctx, st, item); err != nil {
		return from, err
	}
	next, err := protocol.Next(from, protocol.EventOperatorParked)
	if err != nil {
		return from, fmt.Errorf("%w: %s is %s: %v", errParkRefused, s.Item, from, err)
	}
	item.State, item.ParkedReason, item.ParkedDetail, item.ReadySha = next, factoryv1.ParkedReason_PARKED_REASON_OPERATOR, s.Reason, ""
	item.UpdateTime = timestamppb.New(now())
	out, err := proto.Marshal(item)
	if err != nil {
		return from, fmt.Errorf("factoryctl: marshal %s: %w", s.Item, err)
	}
	if _, err := st.Put(ctx, s.Item, out, gen); err != nil {
		return from, fmt.Errorf("factoryctl: write %s (it changed since it was read; re-run): %w", s.Item, err)
	}
	return from, nil
}

// parkable refuses an item whose attempt is live or that holds the slot.
func parkable(ctx context.Context, st store.Store, item *factoryv1.Item) error {
	attempts := item.GetAttempts()
	if protocol.HoldsSlot(item.GetState()) && (len(attempts) == 0 || attempts[len(attempts)-1].GetOutcome() == factoryv1.Attempt_OUTCOME_UNSPECIFIED) {
		return fmt.Errorf("%w: %s has a live attempt in %s; wait for the controller to observe it", errParkRefused, item.GetName(), item.GetState())
	}
	pilot := &factoryv1.PilotState{}
	data, _, err := st.Get(ctx, intake.PilotStateName)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("factoryctl: read %s: %w", intake.PilotStateName, err)
	}
	if err := proto.Unmarshal(data, pilot); err != nil {
		return fmt.Errorf("factoryctl: decode %s: %w", intake.PilotStateName, err)
	}
	if pilot.GetSlot().GetItem() == item.GetName() {
		return fmt.Errorf("%w: %s holds the worker slot (epoch %d); wait for the controller to release it", errParkRefused, item.GetName(), pilot.GetSlot().GetEpoch())
	}
	return nil
}
