package review

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// FindingIDPrefix is the prefix every finding ID of a round carries:
// `R{round}-`.
func FindingIDPrefix(round int32) string { return fmt.Sprintf("R%d-", round) }

// FindingID is the n-th finding ID of a round, `R{round}-{nn}`.
func FindingID(round int32, n int) string { return fmt.Sprintf("%s%02d", FindingIDPrefix(round), n) }

// EarlierFinding is one of the critic's own earlier findings on the item,
// as a later review attempt receives it (contracts/review.md, *Critic
// protocol* 1): the ID, the controller's fingerprint and the finding's
// text. It carries no disposition, no operator decline and no other
// feedback.
type EarlierFinding struct {
	ID           string `json:"id"`
	Round        int32  `json:"round"`
	Fingerprint  string `json:"fingerprint"`
	Criterion    string `json:"criterion"`
	Severity     string `json:"severity"`
	FindingClass string `json:"finding_class"`
	Path         string `json:"path"`
	Line         int32  `json:"line"`
	Summary      string `json:"summary"`
	MinimalFix   string `json:"minimal_fix,omitempty"`
}

// EarlierFindings lists each finding the item's receipts carry once, in
// the order the critic first reported them: receipts by ascending epoch,
// findings in receipt order. A receipt repeats an earlier round's finding
// as its RESOLVED (or CLOSED_DECLINED) entry; only the first occurrence of
// an ID is kept, with the round of the receipt that first carried it.
func EarlierFindings(receipts []*factoryv1.ReviewReceipt) []EarlierFinding {
	ordered := append([]*factoryv1.ReviewReceipt(nil), receipts...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].GetEpoch() < ordered[j].GetEpoch() })
	seen := map[string]bool{}
	var out []EarlierFinding
	for _, r := range ordered {
		for _, t := range r.GetFindings() {
			f := t.GetFinding()
			if seen[f.GetId()] {
				continue
			}
			seen[f.GetId()] = true
			out = append(out, EarlierFinding{
				ID: f.GetId(), Round: r.GetRound(), Fingerprint: t.GetFingerprint(),
				Criterion: f.GetCriterion(), Severity: f.GetSeverity().String(), FindingClass: f.GetFindingClass().String(),
				Path: f.GetPath(), Line: f.GetLine(), Summary: f.GetSummary(), MinimalFix: f.GetMinimalFix(),
			})
		}
	}
	return out
}

// FindingIDs is the set of finding IDs the receipts carry; a new manifest
// may reuse none of them (ManifestRequest.EarlierIDs).
func FindingIDs(receipts []*factoryv1.ReviewReceipt) map[string]bool {
	ids := map[string]bool{}
	for _, r := range receipts {
		for _, t := range r.GetFindings() {
			ids[t.GetFinding().GetId()] = true
		}
	}
	return ids
}

// RenderEarlierFindings is the JSON array a review attempt receives (the
// `critic_findings` member of credentials.json); `[]` when there are none.
func RenderEarlierFindings(findings []EarlierFinding) ([]byte, error) {
	if findings == nil {
		findings = []EarlierFinding{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(findings); err != nil {
		return nil, fmt.Errorf("review: render earlier findings: %w", err)
	}
	return buf.Bytes(), nil
}

// ParseEarlierFindings reads RenderEarlierFindings' output; empty data is
// no findings.
func ParseEarlierFindings(data []byte) ([]EarlierFinding, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var out []EarlierFinding
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("review: parse earlier findings: %w", err)
	}
	return out, nil
}

// NextFindingNumber is the first number a review of round may use: one
// past the highest `R{round}-nn` among the earlier findings, or 1. A round
// is reviewed again when the PR head moved or operator feedback sent the
// item back before remediation, so the earlier receipts of the same round
// already hold some of its IDs.
func NextFindingNumber(round int32, earlier []EarlierFinding) int {
	prefix := FindingIDPrefix(round)
	next := 1
	for _, f := range earlier {
		rest, ok := strings.CutPrefix(f.ID, prefix)
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(rest); err == nil && n >= next {
			next = n + 1
		}
	}
	return next
}
