package e2e_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// TestRemediationAttemptReceivesRemainingFindings: every work attempt
// claimed from REMEDIATING receives, in its feedback.json, the remaining
// accept findings of the receipt that sent the item there (FR-014,
// publisher README). Regression test for a bug this harness found: critic
// records were keyed `critic:{fingerprint}` and written create-only, so a
// finding the critic re-raised in round 2 collided with the round-1 record
// (already CONSUMED, keyed to the old head) and the round-2 remediation
// attempt was delivered no critic finding. Critic IDs are now round-scoped,
// `critic:{receipt_epoch}:{fingerprint}`.
func TestRemediationAttemptReceivesRemainingFindings(t *testing.T) {
	w := newWorld(t, "docs/")
	w.admit()
	for n := 1; n <= maxSteps && w.item().GetState() != factoryv1.Item_STATE_PARKED; n++ {
		w.step(n)
	}
	item := w.item()
	checked := 0
	for _, a := range item.GetAttempts() {
		if a.GetKind() != factoryv1.Attempt_KIND_REVIEW {
			continue
		}
		receipt, err := review.Load(w.ctx, w.state, itemName, a.GetEpoch())
		if err != nil {
			continue
		}
		next := a.GetEpoch() + 1
		if next > item.GetEpoch() {
			continue // the last receipt parked the item; no remediation follows
		}
		delivered := w.signer.delivered[next]
		for _, f := range review.RemainingAccept(receipt, feedback.Declined(item)) {
			checked++
			id := feedback.CriticID(a.GetEpoch(), f.GetFingerprint())
			if !slices.Contains(delivered, id) {
				t.Errorf("remediation attempt %d was not delivered %s (finding %s of receipt %d); feedback.json carried %v; record %v",
					next, id, f.GetFinding().GetId(), a.GetEpoch(), delivered, w.feedbackRecords()[id])
			}
		}
	}
	if checked < 2 {
		t.Fatalf("checked %d remediation deliveries, want one per remediation round", checked)
	}
}

// TestCriticFindingIDsAreUniqueAndEarlierFindingsDelivered: over the
// remediation loop, every finding a receipt first carries is
// `R{receipt round}-nn`, no ID names two different findings of the item,
// and each review attempt after the item's first receipt is delivered the
// IDs of every earlier receipt's findings as critic_findings, never as
// feedback (contracts/review.md, *Critic protocol* 1, *Triage*).
func TestCriticFindingIDsAreUniqueAndEarlierFindingsDelivered(t *testing.T) {
	w := newWorld(t, "docs/")
	w.admit()
	for n := 1; n <= maxSteps && w.item().GetState() != factoryv1.Item_STATE_PARKED; n++ {
		w.step(n)
	}
	byID := map[string]*factoryv1.Finding{}
	var receipts []*factoryv1.ReviewReceipt
	checked := 0
	for _, a := range w.item().GetAttempts() {
		if a.GetKind() != factoryv1.Attempt_KIND_REVIEW {
			continue
		}
		earlier := review.FindingIDs(receipts)
		got := w.signer.criticFindings[a.GetEpoch()]
		if len(got) != len(earlier) || len(w.signer.delivered[a.GetEpoch()]) != 0 {
			t.Errorf("review %d was delivered critic findings %v and feedback %v, want the IDs %v", a.GetEpoch(), got, w.signer.delivered[a.GetEpoch()], earlier)
		}
		for _, id := range got {
			if !earlier[id] {
				t.Errorf("review %d was delivered %s, which no earlier receipt carries", a.GetEpoch(), id)
			}
		}
		receipt, err := review.Load(w.ctx, w.state, itemName, a.GetEpoch())
		if err != nil {
			continue
		}
		for _, f := range receipt.GetFindings() {
			id := f.GetFinding().GetId()
			if prev, seen := byID[id]; seen {
				if !proto.Equal(prev, f.GetFinding()) {
					t.Errorf("%s names two findings: %v and %v", id, prev, f.GetFinding())
				}
				continue
			}
			checked++
			byID[id] = f.GetFinding()
			if !strings.HasPrefix(id, review.FindingIDPrefix(receipt.GetRound())) {
				t.Errorf("receipt %d (round %d) reports %s", a.GetEpoch(), receipt.GetRound(), id)
			}
		}
		receipts = append(receipts, receipt)
	}
	if checked < 2 || len(receipts) < 2 {
		t.Fatalf("checked %d findings over %d receipts, want findings in at least two rounds", checked, len(receipts))
	}
}

// TestSignedPutRequiresTheContentLengthRange: the fake signed-URL server
// refuses a PUT that does not send the content-length-range header the
// signer binds (as Cloud Storage does), so the e2e proves the launcher
// sends it on every manifest and log upload.
func TestSignedPutRequiresTheContentLengthRange(t *testing.T) {
	// Arrange
	clock := &fakeClock{now: start}
	s := newSignedObjects(t, store.NewMemory(), clock)
	url, err := s.SignedURL("attempts/x/1/manifest.json", http.MethodPut, start.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	put := func(header string) int {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, url, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			req.Header.Set(contentLengthRangeHeader, header)
		}
		resp, err := s.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Act
	missing, wrong, signed := put(""), put("0,1"), put(contentLengthRange)

	// Assert
	if missing != http.StatusForbidden || wrong != http.StatusForbidden || signed != http.StatusOK {
		t.Fatalf("missing %d wrong %d signed %d", missing, wrong, signed)
	}
}
