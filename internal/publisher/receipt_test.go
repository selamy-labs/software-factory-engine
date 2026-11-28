package publisher_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/feedback"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	"github.com/selamy-labs/software-factory-engine/internal/review"
	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const rubricPath = "specs/002-single-worker-batch-pilot/rubric.md"

// testRubric is a rubric with the criteria the tests' findings name.
const testRubric = `# Rubric

| ID | Criterion | Default class |
| --- | --- | --- |
| C01 | Scope respected | ` + "`ACCEPTANCE`" + ` |
| C03 | Tests for changed behaviour | ` + "`CORRECTNESS`" + ` |
| C05 | No placeholder | ` + "`MAINTAINABILITY`" + ` |
`

func jobRequestName(epoch int64) string {
	return fmt.Sprintf("items/%s/jobs/%d", credentials.ItemID(itemName), epoch)
}

// reviewManifest is a valid critic manifest for epoch at reviewed with the
// findings, at the review round the controller renders (remediation_rounds
// + 1); the verdict follows the blocker count.
func (f *fixture) reviewManifest(epoch int64, reviewed string, findings ...*factoryv1.Finding) *factoryv1.ReviewManifest {
	m := &factoryv1.ReviewManifest{
		Item: itemName, Epoch: epoch, Round: f.item().GetRemediationRounds() + 1, ReviewedSha: reviewed, BaseSha: f.base.String(),
		RubricSha256: f.cfg.Rubric.SHA256, Verdict: factoryv1.Verdict_VERDICT_SHIP, Findings: findings,
	}
	if review.BlockerCount(findings) > 0 {
		m.Verdict = factoryv1.Verdict_VERDICT_REVISE
	}
	return m
}

// criticManifest uploads the launcher's manifest.json for a review
// attempt: the epoch, the outcome and the protojson ReviewManifest.
func (f *fixture) criticManifest(epoch int64, m *factoryv1.ReviewManifest) {
	f.t.Helper()
	review, err := protojson.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"epoch": epoch, "outcome": "succeeded", "review": json.RawMessage(review)})
	if err != nil {
		f.t.Fatal(err)
	}
	f.rawManifest(epoch, data)
}

func (f *fixture) rawManifest(epoch int64, data []byte) {
	f.t.Helper()
	name := credentials.ManifestObject(credentials.ItemID(itemName), epoch)
	_, gen, _ := f.artifacts.Get(f.ctx, name)
	if _, err := f.artifacts.Put(f.ctx, name, data, gen); err != nil {
		f.t.Fatal(err)
	}
	f.rebind(epoch)
}

func blocker(id, path string) *factoryv1.Finding {
	return &factoryv1.Finding{Id: id, Criterion: "C03", Severity: factoryv1.Severity_SEVERITY_BLOCKER, FindingClass: factoryv1.FindingClass_FINDING_CLASS_CORRECTNESS, Path: path, Line: 7, Summary: "untested branch", MinimalFix: "add a test"}
}

func nit(id, path string) *factoryv1.Finding {
	return &factoryv1.Finding{Id: id, Criterion: "C05", Severity: factoryv1.Severity_SEVERITY_NIT, FindingClass: factoryv1.FindingClass_FINDING_CLASS_STYLE, Path: path, Summary: "naming"}
}

// storedReceipt returns the receipt's raw bytes and generation, or nil.
func (f *fixture) storedReceipt(epoch int64) ([]byte, int64) {
	f.t.Helper()
	data, gen, err := f.state.Get(f.ctx, review.ReceiptName(itemName, epoch))
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return data, gen
}

// reviewing takes the admitted item through its first publication and CI
// success to a succeeded review attempt at epoch 2 and returns the head.
func (f *fixture) reviewing() string {
	f.t.Helper()
	c1 := f.publishFirst()
	f.ci(c1.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(2, c1.String())
	return c1.String()
}

func TestCleanCriticManifestRecordsTheReceiptAndBecomesReady(t *testing.T) {
	// Arrange: a SHIP manifest with one nit at the reviewed head.
	f := newFixture(t)
	head := f.reviewing()
	f.criticManifest(2, f.reviewManifest(2, head, nit("R1-01", "pkg/a.go")))

	// Act.
	report := f.pass("receipt")

	// Assert: READY at the head (A7 is asserted by pass), and the receipt
	// the publisher recorded pins the manifest, the CI run and the route.
	item := f.item()
	if item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != head {
		t.Fatalf("%s ready %q: %v", item.GetState(), item.GetReadySha(), report.Actions)
	}
	r, err := review.Load(f.ctx, f.state, itemName, 2)
	if err != nil {
		t.Fatal(err)
	}
	name := credentials.ManifestObject(credentials.ItemID(itemName), 2)
	data, gen, _ := f.artifacts.Get(f.ctx, name)
	ref := r.GetManifest()
	switch {
	case r.GetReviewedSha() != head || r.GetBaseSha() != f.base.String() || r.GetVerdict() != factoryv1.Verdict_VERDICT_SHIP:
		t.Fatalf("receipt pins %v", r)
	case r.GetCriticRoute() != credentials.ModelRouteNone || r.GetRubricSha256() != f.cfg.Rubric.SHA256:
		t.Fatalf("route %q rubric %q", r.GetCriticRoute(), r.GetRubricSha256())
	case r.GetCiResult().GetConclusion() != factoryv1.CiResult_CONCLUSION_SUCCESS || r.GetCiResult().GetHeadSha() != head:
		t.Fatalf("ci %v", r.GetCiResult())
	case ref.GetObject() != name || ref.GetGeneration() != gen || ref.GetSha256() != review.SHA256Hex(data):
		t.Fatalf("manifest ref %v", ref)
	case len(r.GetFindings()) != 1 || r.GetFindings()[0].GetDisposition() != factoryv1.Disposition_DISPOSITION_DEFER:
		t.Fatalf("findings %v", r.GetFindings())
	}
	if !strings.Contains(strings.Join(report.Actions, ";"), "receipt "+review.ReceiptName(itemName, 2)+" recorded") {
		t.Fatalf("actions %v", report.Actions)
	}
}

func TestReviseManifestRemediatesThenTheNextRoundResolves(t *testing.T) {
	// Arrange: a REVISE manifest with one blocker.
	f := newFixture(t)
	c1 := f.reviewing()
	finding := blocker("R1-01", "pkg/a.go")
	f.criticManifest(2, f.reviewManifest(2, c1, finding))

	// Act.
	f.pass("revise")

	// Assert: REMEDIATING, the blocker accepted in the receipt and recorded
	// as claimable critic feedback at the reviewed head.
	fp := review.Fingerprint(finding)
	rec := f.feedbackRecords()[feedback.CriticID(2, fp)]
	if st := f.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING || rec.GetSource() != factoryv1.FeedbackItem_SOURCE_CRITIC || rec.GetHeadSha() != c1 || !strings.Contains(rec.GetBody(), "Minimal fix: add a test") {
		t.Fatalf("%s record %v", st, rec)
	}
	r1, _ := review.Load(f.ctx, f.state, itemName, 2)
	if r1.GetVerdict() != factoryv1.Verdict_VERDICT_REVISE || r1.GetFindings()[0].GetDisposition() != factoryv1.Disposition_DISPOSITION_ACCEPT {
		t.Fatalf("round 1 receipt %v", r1)
	}

	// Arrange: the remediation is published; a review attempt fails with a
	// missing manifest (no receipt), then a model-backed critic reports
	// nothing at the new head.
	c2 := f.workAttempt(3, plumbing.NewHash(c1), changed(map[string]github.File{"pkg/a.go": {Content: "v2\n"}}), feedback.CriticID(2, fp))
	f.pass("publish")
	f.ci(c2.String(), factoryv1.CiResult_CONCLUSION_SUCCESS)
	f.pass("ci")
	f.reviewAttempt(4, c2.String())
	f.pass("no manifest")
	if st := f.item().GetState(); st != factoryv1.Item_STATE_REVIEWING {
		t.Fatalf("after a missing manifest: %s", st)
	}
	f.reviewAttempt(5, c2.String())
	req := &factoryv1.JobRequest{}
	data, _, _ := f.state.Get(f.ctx, jobRequestName(5))
	if err := proto.Unmarshal(data, req); err != nil {
		t.Fatal(err)
	}
	req.ModelRoute = "openrouter"
	f.write(jobRequestName(5), req)
	f.criticManifest(5, f.reviewManifest(5, c2.String()))

	// Act.
	f.pass("round 2")

	// Assert: the round-1 blocker is RESOLVED against the round-1 receipt
	// (the failed attempt in between has none), and the item is READY.
	r2, err := review.Load(f.ctx, f.state, itemName, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.GetFindings()) != 1 || r2.GetFindings()[0].GetDisposition() != factoryv1.Disposition_DISPOSITION_RESOLVED || r2.GetFindings()[0].GetFingerprint() != fp || r2.GetCriticRoute() != "openrouter" {
		t.Fatalf("round 2 receipt %v", r2)
	}
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != c2.String() {
		t.Fatalf("%s ready %q", item.GetState(), item.GetReadySha())
	}
}

// TestF25RejectedReviewManifestIsAnInfraFailure: every way a critic
// manifest can be rejected leaves the item REVIEWING with the attempt
// INFRA_FAILURE (`manifest-rejected: <reason>`) and no receipt; the
// second rejection reaches the infra cap and parks.
func TestF25RejectedReviewManifestIsAnInfraFailure(t *testing.T) {
	type mutation func(f *fixture, m *factoryv1.ReviewManifest)
	cases := []struct {
		want   string
		mutate mutation
		raw    func(f *fixture) []byte
	}{
		{want: string(review.ReasonItemMissing), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.Item = "" }},
		{want: string(review.ReasonItemMismatch), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.Item = "items/other" }},
		{want: string(review.ReasonEpochMismatch), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.Epoch = 1 }},
		{want: string(review.ReasonRoundInvalid), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.Round = 0 }},
		{want: string(review.ReasonRoundMismatch), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.Round = 2 }},
		{want: string(review.ReasonFindingRound), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) {
			m.Findings = []*factoryv1.Finding{nit("R2-01", "pkg/a.go")}
		}},
		{want: string(review.ReasonFindingDuplicate), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) {
			m.Findings = []*factoryv1.Finding{nit("R1-01", "pkg/a.go"), nit("R1-01", "pkg/b.go")}
		}},
		{want: string(review.ReasonRubricPattern), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.RubricSha256 = "XYZ" }},
		{want: string(review.ReasonVerdictInvalid), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.Verdict = factoryv1.Verdict_VERDICT_UNSPECIFIED }},
		{want: string(review.ReasonFindingInvalid), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) {
			m.Findings = []*factoryv1.Finding{nit("bad id", "pkg/a.go")}
		}},
		{want: string(review.ReasonReviewedSHA), mutate: func(f *fixture, m *factoryv1.ReviewManifest) { m.ReviewedSha = f.base.String() }},
		{want: string(review.ReasonBaseSHA), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.BaseSha = strings.Repeat("a", 40) }},
		{want: string(review.ReasonRubricDigest), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) { m.RubricSha256 = strings.Repeat("0", 64) }},
		{want: string(review.ReasonVerdictBlockers), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) {
			m.Findings = []*factoryv1.Finding{blocker("R1-01", "pkg/a.go")}
		}},
		{want: string(review.ReasonCriterionUnknown), mutate: func(_ *fixture, m *factoryv1.ReviewManifest) {
			n := nit("R1-01", "pkg/a.go")
			n.Criterion = "C42"
			m.Findings = []*factoryv1.Finding{n}
		}},
		{want: "attempt records no manifest generation", raw: func(*fixture) []byte { return nil }},
		{want: "manifest is not JSON", raw: func(*fixture) []byte { return []byte("{") }},
		{want: "manifest epoch differs from the attempt (1 is not 2)", raw: func(*fixture) []byte { return []byte(`{"epoch":1,"review":{}}`) }},
		{want: "review member missing", raw: func(*fixture) []byte { return []byte(`{"epoch":2,"outcome":"succeeded"}`) }},
		{want: "review member missing", raw: func(*fixture) []byte { return []byte(`{"epoch":2,"review":null}`) }},
		{want: "review member fails its schema", raw: func(*fixture) []byte { return []byte(`{"epoch":2,"review":{"verdict":"MAYBE"}}`) }},
		{want: "review member fails its schema", raw: func(*fixture) []byte { return []byte(`{"epoch":2,"review":{"unknown_field":1}}`) }},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			// Arrange.
			f := newFixture(t)
			head := f.reviewing()
			switch {
			case tc.mutate != nil:
				m := f.reviewManifest(2, head)
				tc.mutate(f, m)
				f.criticManifest(2, m)
			case tc.raw(f) != nil:
				f.rawManifest(2, tc.raw(f))
			}

			// Act.
			f.pass("rejected")

			// Assert.
			item := f.item()
			a := attemptOf(item, 2)
			if item.GetState() != factoryv1.Item_STATE_REVIEWING || a.GetOutcome() != factoryv1.Attempt_OUTCOME_INFRA_FAILURE || a.GetReason() != "manifest-rejected: "+tc.want {
				t.Fatalf("%s %s %q", item.GetState(), a.GetOutcome(), a.GetReason())
			}
			if data, _ := f.storedReceipt(2); data != nil {
				t.Fatal("receipt recorded for a rejected manifest")
			}
		})
	}
	// The second rejection reaches the infra cap (2) and parks.
	f := newFixture(t)
	head := f.reviewing()
	f.pass("missing")
	f.reviewAttempt(3, head)
	f.pass("missing again")
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_PARKED || item.GetParkedReason() != factoryv1.ParkedReason_PARKED_REASON_ATTEMPT_CAP {
		t.Fatalf("%s %s", item.GetState(), item.GetParkedReason())
	}
}

func TestReceiptIsRecordedOnceAndNeverModified(t *testing.T) {
	// Arrange: the item write after Record crashes.
	f := newFixture(t)
	head := f.reviewing()
	f.criticManifest(2, f.reviewManifest(2, head))
	f.state.beforePut = func(name string) error {
		if name == itemName {
			f.state.beforePut = nil
			return errors.New("crash")
		}
		return nil
	}

	// Act: the crashed pass, a different manifest under the same name, the
	// recovery pass and one more.
	if err := f.passErr("crash"); err == nil {
		t.Fatal("crash not surfaced")
	}
	before, gen := f.storedReceipt(2)
	if before == nil || f.item().GetState() != factoryv1.Item_STATE_REVIEW_RUNNING {
		t.Fatalf("after the crash: receipt %v state %s", before != nil, f.item().GetState())
	}
	f.criticManifest(2, f.reviewManifest(2, head, blocker("R1-01", "pkg/a.go")))
	f.pass("recover")
	f.pass("again")

	// Assert: the first receipt is the truth, byte for byte.
	after, genAfter := f.storedReceipt(2)
	if string(after) != string(before) || genAfter != gen {
		t.Fatal("receipt modified")
	}
	if item := f.item(); item.GetState() != factoryv1.Item_STATE_READY || item.GetReadySha() != head {
		t.Fatalf("%s ready %q", item.GetState(), item.GetReadySha())
	}

	// A receipt another pass records between the read and the write wins
	// (ErrReceiptExists is idempotent).
	g := newFixture(t)
	head = g.reviewing()
	g.criticManifest(2, g.reviewManifest(2, head))
	g.state.beforePut = func(name string) error {
		if name == review.ReceiptName(itemName, 2) {
			g.state.beforePut = nil
			g.receipt(2, head, accepted("R9-01", "pkg/a.go"))
		}
		return nil
	}
	g.pass("race")
	if st := g.item().GetState(); st != factoryv1.Item_STATE_REMEDIATING {
		t.Fatalf("the earlier receipt was not applied: %s", st)
	}
}

func TestReceiptStepRefusesAMismatchedDeployment(t *testing.T) {
	// Arrange / Act / Assert per refusal: each is an error and leaves the
	// item REVIEW_RUNNING with no receipt.
	for name, c := range map[string]struct {
		setup func(f *fixture)
		want  error
	}{
		"job request missing": {func(f *fixture) {
			if err := f.state.Delete(f.ctx, jobRequestName(2), 0); err != nil {
				f.t.Fatal(err)
			}
		}, publisher.ErrProtocol},
		"job request pins another rubric": {func(f *fixture) {
			f.write(jobRequestName(2), &factoryv1.JobRequest{Rubric: &factoryv1.PinnedFile{Path: rubricPath, Sha256: strings.Repeat("0", 64)}})
		}, publisher.ErrInvalidConfig},
		"item without base_sha": {func(f *fixture) {
			item := f.item()
			item.BaseSha = ""
			f.write(itemName, item)
		}, review.ErrInvalidRequest},
	} {
		f := newFixture(t)
		head := f.reviewing()
		f.criticManifest(2, f.reviewManifest(2, head))
		c.setup(f)
		if err := f.passErr(name); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v", name, err)
		}
		if data, _ := f.storedReceipt(2); data != nil || f.item().GetState() != factoryv1.Item_STATE_REVIEW_RUNNING {
			t.Fatalf("%s: receipt %v state %s", name, data != nil, f.item().GetState())
		}
	}
	// A job request that does not decode is an error too.
	f := newFixture(t)
	f.reviewing()
	_, gen, _ := f.state.Get(f.ctx, jobRequestName(2))
	if _, err := f.state.Put(f.ctx, jobRequestName(2), []byte{0xff}, gen); err != nil {
		t.Fatal(err)
	}
	if err := f.passErr("undecodable"); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("undecodable job request: %v", err)
	}
}

func TestRubricPinIsRequiredAndLoadedLikeTheController(t *testing.T) {
	// Arrange: the file and its pin.
	dir := t.TempDir()
	file := filepath.Join(dir, "rubric.md")
	if err := os.WriteFile(file, []byte(testRubric), 0o600); err != nil {
		t.Fatal(err)
	}

	// Act.
	pin, err := publisher.LoadRubric(file, rubricPath)
	_, missing := publisher.LoadRubric(filepath.Join(dir, "absent.md"), rubricPath)

	// Assert.
	if err != nil || pin.Path != rubricPath || pin.SHA256 != review.SHA256Hex([]byte(testRubric)) || string(pin.Bytes) != testRubric {
		t.Fatalf("pin %+v: %v", pin, err)
	}
	if missing == nil {
		t.Fatal("missing rubric file loaded")
	}
	for name, mutate := range map[string]func(*publisher.Config){
		"unpinned":   func(c *publisher.Config) { c.Rubric = publisher.Rubric{} },
		"tampered":   func(c *publisher.Config) { c.Rubric.Bytes = []byte("other") },
		"infra cap":  func(c *publisher.Config) { c.InfraCap = 0 },
		"empty path": func(c *publisher.Config) { c.Rubric.Path = "" },
	} {
		cfg := publisher.DefaultConfig()
		cfg.Rubric = pin
		mutate(&cfg)
		if err := cfg.Validate(); !errors.Is(err, publisher.ErrInvalidConfig) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
