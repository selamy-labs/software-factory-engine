package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Rubric is the review rubric the publisher validates critic manifests
// against: the repository path it is pinned under in every review job
// request, its lower-case hex SHA-256 and its bytes. It is the same pin the
// controller renders (Config.Rubric there), loaded the same way.
type Rubric struct {
	Path   string
	SHA256 string
	Bytes  []byte
}

// PinRubric pins data under the repository path: the digest is computed,
// never supplied.
func PinRubric(repositoryPath string, data []byte) Rubric {
	return Rubric{Path: repositoryPath, SHA256: review.SHA256Hex(data), Bytes: data}
}

// LoadRubric reads the rubric file shipped in the image and pins it under
// repositoryPath, as the controller's loadConfig does.
func LoadRubric(file, repositoryPath string) (Rubric, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return Rubric{}, fmt.Errorf("publisher: rubric: %w", err)
	}
	return PinRubric(repositoryPath, data), nil
}

func (r Rubric) validate() error {
	switch {
	case r.Path == "" || len(r.Bytes) == 0:
		return fmt.Errorf("%w: Rubric is not pinned", ErrInvalidConfig)
	case review.SHA256Hex(r.Bytes) != r.SHA256:
		return fmt.Errorf("%w: Rubric bytes do not hash to %s", ErrInvalidConfig, r.SHA256)
	}
	return nil
}

// manifestRejected prefixes the attempt reason of a review attempt whose
// manifest the publisher rejected (F25).
const manifestRejected = "manifest-rejected: "

// Rejections of the launcher envelope around the ReviewManifest; the
// ReviewManifest's own checks are review.ValidateManifest's.
const (
	envelopeNotJSON     = "manifest is not JSON"
	envelopeEpoch       = "manifest epoch differs from the attempt"
	envelopeNoReview    = "review member missing"
	envelopeSchemaFails = "review member fails its schema"
)

// jobRequestName is the controller's durable `items/{item}/jobs/{epoch}`
// record (internal/controller.JobRequestName).
func jobRequestName(item string, epoch int64) string {
	return fmt.Sprintf("items/%s/jobs/%d", credentials.ItemID(item), epoch)
}

// recordReceipt is the first half of the REVIEW_RUNNING step and the one
// writer of ReviewReceipt (contracts/review.md, *Manifest validation* and
// *ReviewReceipt*). For a succeeded review attempt without a receipt it
// reads the attempt's manifest by name, validates its `review` member
// against the pins, triages it, reads the protected check on reviewed_sha
// and records the receipt create-once. done is true when the step moved
// the item instead (a rejected manifest is INFRA_FAILURE, F25) and
// applyReceipt must not run.
func (t *tick) recordReceipt(ctx context.Context, attempt *factoryv1.Attempt) (done bool, err error) {
	_, err = review.Load(ctx, t.p.State, t.item.GetName(), attempt.GetEpoch())
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	req, err := t.reviewRequest(ctx, attempt.GetEpoch())
	if err != nil {
		return false, err
	}
	m, ref, rejection, err := t.reviewManifest(ctx, attempt)
	if err != nil {
		return false, err
	}
	if rejection == "" {
		rejection, err = t.validateReview(ctx, m, attempt, req.GetReviewRound())
	}
	if err != nil {
		return false, err
	}
	if rejection != "" {
		return true, t.rejectManifest(ctx, attempt, rejection)
	}
	receipt, err := t.buildReceipt(ctx, m, ref, req.GetModelRoute())
	if err != nil {
		return false, err
	}
	err = review.Record(ctx, t.p.State, receipt)
	if errors.Is(err, review.ErrReceiptExists) {
		// A concurrent or crashed pass recorded it first; the first write is
		// the truth and applyReceipt loads it.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	t.report.act("%s: receipt %s recorded (%s, %d findings)", t.item.GetName(), receipt.GetName(), receipt.GetVerdict(), len(receipt.GetFindings()))
	return false, nil
}

// reviewRequest reads the review attempt's JobRequest: the route its
// critic ran on (`none` for the scripted fixture critic) and its
// review_round. A request pinned to another rubric than this publisher's
// is a deployment mismatch, not the critic's fault: the pass fails and
// nothing is recorded.
func (t *tick) reviewRequest(ctx context.Context, epoch int64) (*factoryv1.JobRequest, error) {
	name := jobRequestName(t.item.GetName(), epoch)
	data, _, err := t.p.State.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: %s has a review attempt without %s", ErrProtocol, t.item.GetName(), name)
	}
	if err != nil {
		return nil, fmt.Errorf("publisher: read %s: %w", name, err)
	}
	req := &factoryv1.JobRequest{}
	if err := proto.Unmarshal(data, req); err != nil {
		return nil, fmt.Errorf("publisher: decode %s: %w", name, err)
	}
	pin := t.p.Config.Rubric
	if req.GetRubric().GetSha256() != pin.SHA256 || req.GetRubric().GetPath() != pin.Path {
		return nil, fmt.Errorf("%w: %s pins rubric %s@%s, publisher %s@%s", ErrInvalidConfig, name,
			req.GetRubric().GetPath(), req.GetRubric().GetSha256(), pin.Path, pin.SHA256)
	}
	return req, nil
}

// reviewEnvelope is the part of the launcher's manifest.json the receipt
// step reads.
type reviewEnvelope struct {
	Epoch  int64           `json:"epoch"`
	Review json.RawMessage `json:"review"`
}

// reviewManifest reads `attempts/{item}/{epoch}/manifest.json` by name and
// parses its `review` member. A non-empty rejection names why the envelope
// itself is unusable; err is a dependency failure.
func (t *tick) reviewManifest(ctx context.Context, attempt *factoryv1.Attempt) (*factoryv1.ReviewManifest, *factoryv1.ObjectRef, string, error) {
	name := credentials.ManifestObject(credentials.ItemID(t.item.GetName()), attempt.GetEpoch())
	data, reject, err := readBound(ctx, t.p.Artifacts, name, attempt.GetManifest())
	if err != nil {
		return nil, nil, "", err
	}
	if reject != nil {
		return nil, nil, string(reject.Reason), nil
	}
	env := &reviewEnvelope{}
	switch {
	case json.Unmarshal(data, env) != nil:
		return nil, nil, envelopeNotJSON, nil
	case env.Epoch != attempt.GetEpoch():
		return nil, nil, fmt.Sprintf("%s (%d is not %d)", envelopeEpoch, env.Epoch, attempt.GetEpoch()), nil
	case len(env.Review) == 0 || string(env.Review) == "null":
		return nil, nil, envelopeNoReview, nil
	}
	m := &factoryv1.ReviewManifest{}
	if err := protojson.Unmarshal(env.Review, m); err != nil {
		return nil, nil, envelopeSchemaFails, nil
	}
	return m, attempt.GetManifest(), "", nil
}

// validateReview runs review.ValidateManifest against the pins: the item
// and the attempt's epoch, the request's review_round, reviewed_sha = the
// attempt's parent_sha, base_sha = the item's, the publisher's rubric, and
// the finding IDs of the item's earlier receipts (none may be reused). A
// RejectError becomes the rejection text; an invalid request is the
// publisher's own fault and is returned as an error.
func (t *tick) validateReview(ctx context.Context, m *factoryv1.ReviewManifest, attempt *factoryv1.Attempt, round int32) (string, error) {
	earlier, err := t.receipts(ctx)
	if err != nil {
		return "", err
	}
	pin := t.p.Config.Rubric
	err = review.ValidateManifest(m, review.ManifestRequest{
		Item: t.item.GetName(), Epoch: attempt.GetEpoch(), Round: round, ReviewedSHA: attempt.GetParentSha(),
		BaseSHA: t.item.GetBaseSha(), RubricSHA256: pin.SHA256, Rubric: pin.Bytes,
		EarlierIDs: review.FindingIDs(earlier),
	})
	var rej *review.RejectError
	if errors.As(err, &rej) {
		return string(rej.Reason), nil
	}
	return "", err
}

// buildReceipt triages the validated manifest against the previous
// round's receipt, the declined set and the round counter, and pins the
// protected check run on reviewed_sha.
func (t *tick) buildReceipt(ctx context.Context, m *factoryv1.ReviewManifest, ref *factoryv1.ObjectRef, route string) (*factoryv1.ReviewReceipt, error) {
	prev, err := t.previousReceipt(ctx, m.GetEpoch())
	if err != nil {
		return nil, err
	}
	owner, repo, err := t.repo()
	if err != nil {
		return nil, err
	}
	ci, err := t.p.GitHub.CheckRun(ctx, owner, repo, m.GetReviewedSha(), t.pol.CICheckName, t.pol.CIAppID)
	if err != nil {
		return nil, err
	}
	triaged := review.Triage(m.GetFindings(), prev, feedback.Declined(t.item), t.item.GetRemediationRounds(), t.p.Config.RemediationCap)
	return review.BuildReceipt(m, triaged, ci, ref, route, t.p.Now()), nil
}

// previousReceipt is the receipt of the latest earlier review attempt that
// has one (a failed review attempt has none), nil in round 1.
func (t *tick) previousReceipt(ctx context.Context, epoch int64) (*factoryv1.ReviewReceipt, error) {
	attempts := t.item.GetAttempts()
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.GetKind() != factoryv1.Attempt_KIND_REVIEW || a.GetEpoch() >= epoch {
			continue
		}
		r, err := review.Load(ctx, t.p.State, t.item.GetName(), a.GetEpoch())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		return r, err
	}
	return nil, nil
}

// rejectManifest is F25: the review attempt is re-recorded INFRA_FAILURE
// with the rejection and the item leaves REVIEW_RUNNING by
// EventAttemptFailed, or parks (ATTEMPT_CAP) when the infra cap is now
// reached. No receipt is ever written for it.
func (t *tick) rejectManifest(ctx context.Context, attempt *factoryv1.Attempt, rejection string) error {
	attempt.Outcome = factoryv1.Attempt_OUTCOME_INFRA_FAILURE
	attempt.Reason = manifestRejected + rejection
	t.report.act("%s: epoch %d review manifest rejected: %s", t.item.GetName(), attempt.GetEpoch(), rejection)
	if infraFailures(t.item) >= t.p.Config.InfraCap {
		return t.transition(ctx, protocol.EventCapReached, factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP)
	}
	return t.transition(ctx, protocol.EventAttemptFailed, factoryv1.ParkedReason_PARKED_REASON_UNSPECIFIED)
}

// infraFailures counts the attempts that count toward the infra cap:
// INFRA_FAILURE, TIMEOUT and CANCELLED share it (data-model.md, as the
// controller counts them).
func infraFailures(item *factoryv1.Item) int32 {
	var n int32
	for _, a := range item.GetAttempts() {
		switch a.GetOutcome() {
		case factoryv1.Attempt_OUTCOME_INFRA_FAILURE, factoryv1.Attempt_OUTCOME_TIMEOUT, factoryv1.Attempt_OUTCOME_CANCELLED:
			n++
		}
	}
	return n
}
