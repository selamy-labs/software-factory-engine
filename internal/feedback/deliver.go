package feedback

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// DefaultCIBound is how long a claim waits for CI on the head before the
// item parks with CI_TIMEOUT (D13).
const DefaultCIBound = 2 * time.Hour

// Settled is the claim gate after a publication (*Settled set*). ok is true
// when a work claim may proceed: the branch does not exist yet (the first
// claim is never blocked), or CI on the head concluded and, when it
// concluded success, the head's receipt exists. Any conclusion other than
// success (failure, cancelled, timed out, skipped) settles the head: the
// controller counts it, not this gate. park is true when CI has not
// concluded and more than bound has passed since ciStarted (CI_TIMEOUT);
// ok and park are never both true. A nil ci is an unconcluded run.
func Settled(ci *factoryv1.CiResult, receiptExists, branchExists bool, ciStarted, now time.Time, bound time.Duration) (ok, park bool) {
	switch {
	case !branchExists:
		return true, false
	case ci.GetConclusion() == factoryv1.CiResult_CONCLUSION_UNSPECIFIED:
		return false, now.Sub(ciStarted) > bound
	case ci.GetConclusion() == factoryv1.CiResult_CONCLUSION_SUCCESS:
		return receiptExists, false
	}
	return true, false
}

// Delivered is one entry of feedback.json. Every field is data; the body is
// always a JSON string, never interpreted.
type Delivered struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	HeadSHA string `json:"head_sha"`
	Path    string `json:"path"`
	Line    int32  `json:"line"`
	Body    string `json:"body"`
}

// RenderDelivery renders feedback.json for an attempt: a JSON array, one
// Delivered per item in order, an empty array for no items. The body of
// every item is a JSON string, so instruction-like text reaches the worker
// only as quoted data (F26). An item that must never reach a worker, one
// whose source is not deliverable or whose disposition is STALE or
// CLOSED_DECLINED, is ErrNotClaimable (A8).
func RenderDelivery(items []*factoryv1.FeedbackItem) ([]byte, error) {
	out := make([]Delivered, 0, len(items))
	for _, it := range items {
		if !deliverable[it.GetSource()] || !deliveredDisposition[it.GetDisposition()] {
			return nil, fmt.Errorf("%w: %s is %s/%s", ErrNotClaimable, it.GetId(), it.GetSource(), it.GetDisposition())
		}
		out = append(out, Delivered{
			ID:      it.GetId(),
			Source:  it.GetSource().String(),
			HeadSHA: it.GetHeadSha(),
			Path:    it.GetPath(),
			Line:    it.GetLine(),
			Body:    it.GetBody(),
		})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return nil, fmt.Errorf("feedback: render: %w", err)
	}
	return buf.Bytes(), nil
}

// deliveredDisposition are the dispositions an item may have when it is
// rendered: claimed on this pass (CONSUMED) or about to be (OPEN).
var deliveredDisposition = map[factoryv1.FeedbackItem_Disposition]bool{
	factoryv1.FeedbackItem_DISPOSITION_OPEN:     true,
	factoryv1.FeedbackItem_DISPOSITION_CONSUMED: true,
}
