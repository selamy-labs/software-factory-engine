package intake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// ErrRequestKeyConflict indicates a key was already bound to another request.
var ErrRequestKeyConflict = errors.New("intake: request key already bound to another request")

// Stripes serialize retries of the same key without retaining unbounded keys.
var keyedAdmissionLocks [64]sync.Mutex

// AdmitWithKey resumes the same durable admission for a repeated request key.
func AdmitWithKey(ctx context.Context, key string, req *factoryv1.IntakeRequest, cfg Config, deps Deps) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	if key == "" || len(key) > 256 || req == nil {
		return nil, nil, fmt.Errorf("intake: invalid request key or request")
	}
	sum := sha256.Sum256([]byte(key))
	lock := &keyedAdmissionLocks[int(sum[0])%len(keyedAdmissionLocks)]
	lock.Lock()
	defer lock.Unlock()
	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	if err := deps.validate(); err != nil {
		return nil, nil, err
	}
	requestBytes, err := (proto.MarshalOptions{Deterministic: true}).Marshal(normalize(req, cfg))
	if err != nil {
		return nil, nil, err
	}
	name := "index/intake_requests/" + sha256Hex([]byte(key))
	digest := sha256Hex(requestBytes)
	reservation, err := readReservation(ctx, deps.Store, name)
	if errors.Is(err, store.ErrNotFound) {
		reservation, err = reserveAdmission(ctx, name, digest, req, cfg, deps)
	}
	if err != nil {
		return nil, nil, err
	}
	if reservation.GetRequestSha256() != digest {
		return nil, nil, ErrRequestKeyConflict
	}
	return resumeAdmission(ctx, reservation, cfg, deps.Store)
}

func readReservation(ctx context.Context, s store.Store, name string) (*factoryv1.IntakeReservation, error) {
	data, _, err := s.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	r := &factoryv1.IntakeReservation{}
	if err := proto.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("intake: decode reservation: %w", err)
	}
	return r, nil
}

func reserveAdmission(ctx context.Context, name, digest string, req *factoryv1.IntakeRequest, cfg Config, deps Deps) (*factoryv1.IntakeReservation, error) {
	if len(deps.SpecBytes) == 0 {
		return nil, fmt.Errorf("%w: SpecBytes is empty", ErrInvalidDeps)
	}
	v, err := evaluate(ctx, req, cfg, deps)
	if err != nil {
		return nil, err
	}
	if err := checkSpecScope(cfg.SpecPath, deps.SpecBytes); err != nil {
		return nil, err
	}
	id := deps.NewItemID()
	if !itemIDPattern.MatchString(id) {
		return nil, fmt.Errorf("%w: invalid item ID", ErrInvalidDeps)
	}
	now := deps.Now()
	r := &factoryv1.IntakeReservation{RequestSha256: digest, ItemId: id}
	if err := populateReservation(ctx, r, v, cfg, deps, now); err != nil {
		return nil, err
	}
	data, err := proto.Marshal(r)
	if err != nil {
		return nil, err
	}
	if _, err = deps.Store.Put(ctx, name, data, 0); errors.Is(err, store.ErrPreconditionFailed) {
		return readReservation(ctx, deps.Store, name)
	}
	return r, err
}

func populateReservation(ctx context.Context, r *factoryv1.IntakeReservation, v *verdict, cfg Config, deps Deps, now time.Time) error {
	var err error
	if len(v.reasons) == 0 {
		item, buildErr := v.buildItem(ctx, cfg, deps, r.GetItemId(), now)
		if buildErr != nil && len(v.reasons) == 0 {
			return buildErr
		}
		if buildErr == nil {
			r.Item, err = proto.Marshal(item)
			if err != nil {
				return err
			}
			r.Issue, r.Spec = []byte(v.issue.Body), deps.SpecBytes
		}
	}
	if len(v.reasons) != 0 {
		return setReservationRejection(r, v, now)
	}
	return nil
}

func setReservationRejection(r *factoryv1.IntakeReservation, v *verdict, now time.Time) error {
	data, err := proto.Marshal(v.decision(now))
	if err != nil {
		return err
	}
	r.Rejection = data
	return nil
}

func createOrVerify(ctx context.Context, s store.Store, name string, data []byte) error {
	_, err := s.Put(ctx, name, data, 0)
	if !errors.Is(err, store.ErrPreconditionFailed) {
		return err
	}
	existing, _, err := s.Get(ctx, name)
	if err != nil {
		return err
	}
	if !bytes.Equal(existing, data) {
		return fmt.Errorf("intake: existing object differs: %s", name)
	}
	return nil
}

func resumeAdmission(ctx context.Context, r *factoryv1.IntakeReservation, cfg Config, s store.Store) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	if !itemIDPattern.MatchString(r.GetItemId()) {
		return nil, nil, errors.New("intake: invalid reservation item ID")
	}
	if len(r.GetRejection()) != 0 {
		return resumeRejection(ctx, r, s)
	}
	item := &factoryv1.Item{}
	if err := proto.Unmarshal(r.GetItem(), item); err != nil || item.GetName() != ItemName(r.GetItemId()) {
		return nil, nil, errors.New("intake: invalid reservation item")
	}
	decisionName := DecisionName(r.GetItemId())
	data, _, err := s.Get(ctx, decisionName)
	if err == nil {
		return resumeDecision(ctx, s, item, data)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	return finishAdmission(ctx, r, cfg, s, item)
}

func resumeRejection(ctx context.Context, r *factoryv1.IntakeReservation, s store.Store) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	d := &factoryv1.IntakeDecision{}
	if err := proto.Unmarshal(r.GetRejection(), d); err != nil || d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_REJECTED {
		return nil, nil, errors.New("intake: invalid rejection reservation")
	}
	if err := createOrVerify(ctx, s, DecisionName(r.GetItemId()), r.GetRejection()); err != nil {
		return nil, nil, err
	}
	return d, nil, nil
}

func resumeDecision(ctx context.Context, s store.Store, item *factoryv1.Item, data []byte) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	d := &factoryv1.IntakeDecision{}
	if err := proto.Unmarshal(data, d); err != nil {
		return nil, nil, err
	}
	if d.GetOutcome() == factoryv1.IntakeDecision_OUTCOME_REJECTED && d.GetItem() == "" {
		if err := cleanupKeyed(ctx, s, item); err != nil {
			return nil, nil, err
		}
		return d, nil, nil
	}
	if d.GetOutcome() != factoryv1.IntakeDecision_OUTCOME_ADMITTED || d.GetItem() != item.GetName() {
		return nil, nil, errors.New("intake: decision does not match reservation")
	}
	current, err := readItem(ctx, s, item.GetName())
	return d, current, err
}

func finishAdmission(ctx context.Context, r *factoryv1.IntakeReservation, cfg Config, s store.Store, item *factoryv1.Item) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	owner, repo, err := splitRepository(item.GetRequest())
	if err != nil {
		return nil, nil, err
	}
	objects := []struct {
		name string
		data []byte
	}{
		{IssueName(item.GetName()), r.GetIssue()},
		{SpecName(item.GetName()), r.GetSpec()},
		{item.GetName(), r.GetItem()},
	}
	for _, object := range objects {
		if err := createOrVerify(ctx, s, object.name, object.data); err != nil {
			return nil, nil, err
		}
	}
	index := IndexName(owner, repo, item.GetRequest().GetIssueNumber())
	if err := createKeyedIndex(ctx, s, index, item.GetName()); errors.Is(err, errIndexExists) {
		return rejectKeyed(ctx, s, item, factoryv1.RejectionReason_REJECTION_REASON_DUPLICATE)
	} else if err != nil {
		return nil, nil, err
	}
	return finishActivation(ctx, r, cfg, s, item)
}

func finishActivation(ctx context.Context, r *factoryv1.IntakeReservation, cfg Config, s store.Store, item *factoryv1.Item) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	if err := activateKeyed(ctx, s, cfg, item.GetName()); errors.Is(err, errCapacityLost) {
		return rejectKeyed(ctx, s, item, factoryv1.RejectionReason_REJECTION_REASON_CAPACITY)
	} else if err != nil {
		return nil, nil, err
	}
	d := &factoryv1.IntakeDecision{Outcome: factoryv1.IntakeDecision_OUTCOME_ADMITTED, Item: item.GetName(), DecideTime: item.GetCreateTime()}
	data, err := proto.Marshal(d)
	if err != nil {
		return nil, nil, err
	}
	if err := createOrVerify(ctx, s, DecisionName(r.GetItemId()), data); err != nil {
		return nil, nil, err
	}
	return d, item, nil
}

func createKeyedIndex(ctx context.Context, s store.Store, name, item string) error {
	err := createOrVerify(ctx, s, name, []byte(item))
	if err == nil {
		return nil
	}
	data, _, readErr := s.Get(ctx, name)
	if readErr == nil && !bytes.Equal(data, []byte(item)) {
		return errIndexExists
	}
	return err
}
func rejectKeyed(ctx context.Context, s store.Store, item *factoryv1.Item, reason factoryv1.RejectionReason) (*factoryv1.IntakeDecision, *factoryv1.Item, error) {
	d := &factoryv1.IntakeDecision{Outcome: factoryv1.IntakeDecision_OUTCOME_REJECTED, Reasons: []factoryv1.RejectionReason{reason}, DecideTime: item.GetCreateTime()}
	data, err := proto.Marshal(d)
	if err != nil {
		return nil, nil, err
	}
	id := strings.TrimPrefix(item.GetName(), "items/")
	if err := createOrVerify(ctx, s, DecisionName(id), data); err != nil {
		return nil, nil, err
	}
	if err := cleanupKeyed(ctx, s, item); err != nil {
		return nil, nil, err
	}
	return d, nil, nil
}

func cleanupKeyed(ctx context.Context, s store.Store, item *factoryv1.Item) error {
	if err := cleanupKeyedIndex(ctx, s, item); err != nil {
		return err
	}
	for _, name := range []string{SpecName(item.GetName()), IssueName(item.GetName()), item.GetName()} {
		if err := deleteIfPresent(ctx, s, name); err != nil {
			return err
		}
	}
	return nil
}

func cleanupKeyedIndex(ctx context.Context, s store.Store, item *factoryv1.Item) error {
	owner, repo, err := splitRepository(item.GetRequest())
	if err != nil {
		return err
	}
	index := IndexName(owner, repo, item.GetRequest().GetIssueNumber())
	data, gen, err := s.Get(ctx, index)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && bytes.Equal(data, []byte(item.GetName())) {
		if err := s.Delete(ctx, index, gen); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

func deleteIfPresent(ctx context.Context, s store.Store, name string) error {
	_, generation, err := s.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	err = s.Delete(ctx, name, generation)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func activateKeyed(ctx context.Context, s store.Store, cfg Config, item string) error {
	state, _, err := readPilotState(ctx, s)
	if err != nil {
		return err
	}
	if state.GetActiveItem() == item {
		return nil
	}
	err = activate(ctx, s, cfg, item)
	if err == nil {
		return nil
	}
	state, _, readErr := readPilotState(ctx, s)
	if readErr == nil && state.GetActiveItem() == item {
		return nil
	}
	return err
}
