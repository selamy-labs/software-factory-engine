package review

import (
	"github.com/selamy-labs/software-factory-engine/internal/protocol"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Fingerprint is the controller-computed identity of a finding: the
// lower-case hex SHA-256 over the bytes
//
//	criterion ‖ 0x00 ‖ FindingClass.String() ‖ 0x00 ‖ path
//
// where FindingClass.String() is the proto enum name
// (`FINDING_CLASS_SECURITY`) and ‖ is concatenation. Summary, line, ID,
// severity and minimal_fix are not part of it, so a finding re-raised in
// different words, or at a different line of the same file, has the same
// fingerprint (contracts/review.md, *Manifest validation*).
func Fingerprint(f *factoryv1.Finding) string {
	var b []byte
	b = append(b, f.GetCriterion()...)
	b = append(b, 0)
	b = append(b, f.GetFindingClass().String()...)
	b = append(b, 0)
	b = append(b, f.GetPath()...)
	return SHA256Hex(b)
}

// DeclineKeyID is the declined-set key that closes one finding by its own
// ID, the only way a critical-class finding is closed: `id:` + finding ID.
func DeclineKeyID(findingID string) string { return "id:" + findingID }

// critical lists the classes the contract never auto-closes by fingerprint
// and still accepts at or after the remediation-round cap.
var critical = map[factoryv1.FindingClass]bool{
	factoryv1.FindingClass_FINDING_CLASS_CRASH:           true,
	factoryv1.FindingClass_FINDING_CLASS_SECURITY:        true,
	factoryv1.FindingClass_FINDING_CLASS_DATA_CORRUPTION: true,
	factoryv1.FindingClass_FINDING_CLASS_ACCEPTANCE:      true,
}

// Critical reports whether the class is one of CRASH, SECURITY,
// DATA_CORRUPTION or ACCEPTANCE.
func Critical(c factoryv1.FindingClass) bool { return critical[c] }

// Declined reports whether the operator declined the finding. The declined
// set is Item.declined_fingerprints plus the per-ID keys from DeclineKeyID.
// A fingerprint decline closes every non-critical finding with that
// fingerprint; a critical finding is declined only by its own ID.
func Declined(f *factoryv1.Finding, fingerprint string, declined map[string]bool) bool {
	if declined[DeclineKeyID(f.GetId())] {
		return true
	}
	return declined[fingerprint] && !Critical(f.GetFindingClass())
}

// dispositionAt is the contract's triage table below the two precedence
// rows, applied to a finding that is neither declined nor resolved.
func dispositionAt(f *factoryv1.Finding, atCap bool) factoryv1.Disposition {
	switch {
	case f.GetSeverity() != factoryv1.Severity_SEVERITY_BLOCKER:
		return factoryv1.Disposition_DISPOSITION_DEFER
	case !atCap, Critical(f.GetFindingClass()):
		return factoryv1.Disposition_DISPOSITION_ACCEPT
	default:
		return factoryv1.Disposition_DISPOSITION_DEFER
	}
}

// Triage applies contracts/review.md's table to one round's findings.
//
//   - findings: the validated manifest's findings, in manifest order.
//   - prev: the receipt of the previous round for the same item, or nil in
//     round 1.
//   - declined: Item.declined_fingerprints as a set, plus any per-ID keys
//     (DeclineKeyID).
//   - remediationRounds and cap: the item's counter and the D12 cap; a
//     round is "at or after the cap" when remediationRounds >= cap.
//
// Every finding gets exactly one disposition, in manifest order:
// CLOSED_DECLINED when Declined, else the severity rows. After them come
// the RESOLVED entries: each ACCEPT finding of prev whose fingerprint no
// finding of this round carries, with the previous finding copied, in prev
// order. A previous finding declined in the meantime is CLOSED_DECLINED
// rather than RESOLVED, because the decline precedes resolution in the
// contract's precedence. Severities other than BLOCKER (including an
// unspecified one ValidateManifest would have rejected) are DEFER, so the
// function is total.
func Triage(findings []*factoryv1.Finding, prev *factoryv1.ReviewReceipt, declined map[string]bool, remediationRounds, cap int32) []*factoryv1.TriagedFinding {
	atCap := remediationRounds >= cap
	out := make([]*factoryv1.TriagedFinding, 0, len(findings))
	seen := map[string]bool{}
	for _, f := range findings {
		fp := Fingerprint(f)
		seen[fp] = true
		d := dispositionAt(f, atCap)
		if Declined(f, fp, declined) {
			d = factoryv1.Disposition_DISPOSITION_CLOSED_DECLINED
		}
		out = append(out, &factoryv1.TriagedFinding{Finding: f, Fingerprint: fp, Disposition: d})
	}
	return append(out, resolved(prev, seen, declined)...)
}

// resolved lists prev's ACCEPT findings whose fingerprint this round does
// not carry.
func resolved(prev *factoryv1.ReviewReceipt, seen map[string]bool, declined map[string]bool) []*factoryv1.TriagedFinding {
	var out []*factoryv1.TriagedFinding
	for _, t := range prev.GetFindings() {
		if t.GetDisposition() != factoryv1.Disposition_DISPOSITION_ACCEPT || seen[t.GetFingerprint()] {
			continue
		}
		d := factoryv1.Disposition_DISPOSITION_RESOLVED
		if Declined(t.GetFinding(), t.GetFingerprint(), declined) {
			d = factoryv1.Disposition_DISPOSITION_CLOSED_DECLINED
		}
		out = append(out, &factoryv1.TriagedFinding{Finding: t.GetFinding(), Fingerprint: t.GetFingerprint(), Disposition: d})
	}
	return out
}

// RemainingAccept is the contract's *remaining accept findings*: the
// receipt's ACCEPT findings not declined since (fingerprint declines close
// non-critical classes; critical classes only by their own ID). Readiness,
// I9 and A7 use this set; an empty set from a later decline is the
// `REMEDIATING → READY` transition.
func RemainingAccept(receipt *factoryv1.ReviewReceipt, declined map[string]bool) []*factoryv1.TriagedFinding {
	var out []*factoryv1.TriagedFinding
	for _, t := range receipt.GetFindings() {
		if t.GetDisposition() != factoryv1.Disposition_DISPOSITION_ACCEPT {
			continue
		}
		if Declined(t.GetFinding(), t.GetFingerprint(), declined) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// Outcome maps a triaged receipt to the protocol event the controller
// applies (contracts/review.md, *Outcomes*). A receipt with no remaining
// accept findings is EventReceiptClean even when caps are exhausted: the
// head is verified and nothing is left to fund. Otherwise exhausted caps or
// budget are EventCapReached, and remaining findings EventReceiptAccept.
func Outcome(remaining int, capsExhausted bool) protocol.Event {
	switch {
	case remaining == 0:
		return protocol.EventReceiptClean
	case capsExhausted:
		return protocol.EventCapReached
	default:
		return protocol.EventReceiptAccept
	}
}

// PRState is what the controller re-read from GitHub just before applying
// a verdict.
type PRState struct {
	Open    bool
	HeadSHA string
}

// ApplyGuard is invariant I13: a verdict changes the item only if the PR is
// still open and its head still equals reviewedSHA. When it returns false
// the controller records the receipt anyway (it is a fact about
// reviewedSHA) and applies no transition; the publisher's next pass handles
// the new head.
func ApplyGuard(pr PRState, reviewedSHA string) bool {
	return pr.Open && reviewedSHA != "" && pr.HeadSHA == reviewedSHA
}
