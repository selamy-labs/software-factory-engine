package review

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// ErrReceiptExists is returned by Record when a receipt already exists for
// the name. A receipt is created once and never modified; the caller treats
// the existing one as the truth.
var ErrReceiptExists = errors.New("review: receipt exists")

// ReceiptName is the receipt's object name, `items/{item}/reviewReceipts/
// {epoch}`. item is the item resource name (`items/{id}`), as the manifest
// carries it.
func ReceiptName(item string, epoch int64) string {
	return item + "/reviewReceipts/" + strconv.FormatInt(epoch, 10)
}

// BuildReceipt assembles the create-once record from a validated manifest
// and its triage. ci is the protected run on reviewed_sha, manifestRef the
// manifest object's name, generation and digest, criticRoute the route the
// critic used (`none` for the scripted fixture critic). The manifest is not
// mutated; the triaged entries are shared.
func BuildReceipt(m *factoryv1.ReviewManifest, triaged []*factoryv1.TriagedFinding, ci *factoryv1.CiResult, manifestRef *factoryv1.ObjectRef, criticRoute string, now time.Time) *factoryv1.ReviewReceipt {
	return &factoryv1.ReviewReceipt{
		Name:         ReceiptName(m.GetItem(), m.GetEpoch()),
		Epoch:        m.GetEpoch(),
		ReviewedSha:  m.GetReviewedSha(),
		BaseSha:      m.GetBaseSha(),
		Round:        m.GetRound(),
		Verdict:      m.GetVerdict(),
		RubricSha256: m.GetRubricSha256(),
		CriticRoute:  criticRoute,
		Findings:     triaged,
		CiResult:     ci,
		Manifest:     manifestRef,
		CreateTime:   timestamppb.New(now),
	}
}

// Record writes the receipt create-only at its name. A second Record for
// the same name is ErrReceiptExists whatever its content: the first write
// is the durable truth.
func Record(ctx context.Context, s store.Store, receipt *factoryv1.ReviewReceipt) error {
	if receipt.GetName() == "" {
		return errors.New("review: receipt has no name")
	}
	data, err := proto.Marshal(receipt)
	if err != nil {
		return fmt.Errorf("review: marshal receipt: %w", err)
	}
	if _, err := s.Put(ctx, receipt.GetName(), data, 0); err != nil {
		if errors.Is(err, store.ErrPreconditionFailed) {
			return fmt.Errorf("%w: %s", ErrReceiptExists, receipt.GetName())
		}
		return fmt.Errorf("review: write receipt: %w", err)
	}
	return nil
}

// Load reads the receipt for (item, epoch). Absent: store.ErrNotFound.
func Load(ctx context.Context, s store.Store, item string, epoch int64) (*factoryv1.ReviewReceipt, error) {
	name := ReceiptName(item, epoch)
	data, _, err := s.Get(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("review: read %s: %w", name, err)
	}
	r := &factoryv1.ReviewReceipt{}
	if err := proto.Unmarshal(data, r); err != nil {
		return nil, fmt.Errorf("review: decode %s: %w", name, err)
	}
	return r, nil
}

// DeferralLedger renders the receipt's DEFER findings as the one
// consolidated Markdown comment the publisher posts when the PR is marked
// ready. Rows are ordered by finding ID; a receipt with nothing deferred
// renders a one-line note so the comment is still a complete statement.
func DeferralLedger(receipt *factoryv1.ReviewReceipt) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Deferral ledger: `%s` (round %d)\n\n", receipt.GetReviewedSha(), receipt.GetRound())
	deferred := deferredFindings(receipt)
	if len(deferred) == 0 {
		b.WriteString("No findings were deferred.\n")
		return b.String()
	}
	b.WriteString("Findings the critic reported that no attempt addresses. ")
	fmt.Fprintf(&b, "Receipt `%s`.\n\n", receipt.GetName())
	b.WriteString("| ID | Criterion | Severity | Class | Location | Summary |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for _, f := range deferred {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | `%s` | %s |\n",
			f.GetId(), f.GetCriterion(), shortEnum(f.GetSeverity().String(), "SEVERITY_"),
			shortEnum(f.GetFindingClass().String(), "FINDING_CLASS_"), location(f), cell(f.GetSummary()))
	}
	return b.String()
}

// deferredFindings is the receipt's DEFER findings sorted by ID.
func deferredFindings(receipt *factoryv1.ReviewReceipt) []*factoryv1.Finding {
	var out []*factoryv1.Finding
	for _, t := range receipt.GetFindings() {
		if t.GetDisposition() == factoryv1.Disposition_DISPOSITION_DEFER {
			out = append(out, t.GetFinding())
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].GetId() < out[j].GetId() })
	return out
}

func shortEnum(name, prefix string) string { return strings.TrimPrefix(name, prefix) }

// location is `path:line`, or `path` for a file-wide finding.
func location(f *factoryv1.Finding) string {
	if f.GetLine() == 0 {
		return f.GetPath()
	}
	return fmt.Sprintf("%s:%d", f.GetPath(), f.GetLine())
}

// cell makes free text safe inside one table cell.
func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.Join(strings.Fields(s), " ")
}
