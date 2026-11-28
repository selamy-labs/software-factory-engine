package publisher_test

import (
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/github"
	"github.com/selamy-labs/software-factory-engine/internal/publisher"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// P1: the work manifest is rewritten with the same bytes after the
// controller classified the attempt, as a still-valid signed PUT would. A
// latest read would see identical bytes and publish; P1 reads the recorded
// generation, which is gone, and refuses. Nothing is published.
func TestManifestRewrittenWithTheSameBytesIsRefused(t *testing.T) {
	// Arrange
	f := newFixture(t)
	f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
	name := credentials.ManifestObject("item-a", 1)
	data, gen, err := f.artifacts.Get(f.ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.artifacts.Put(f.ctx, name, data, gen); err != nil {
		t.Fatal(err)
	}

	// Act
	f.pass("same bytes, new generation")

	// Assert
	item := f.item()
	a := item.GetAttempts()[0]
	if a.GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE || !strings.HasPrefix(a.GetReason(), string(publisher.ReasonManifestReplaced)) {
		t.Fatalf("attempt %v", a)
	}
	if item.GetState() != factoryv1.Item_STATE_ADMITTED || len(f.intents()) != 0 || f.head() != "" {
		t.Fatalf("state %s intents %d head %q", item.GetState(), len(f.intents()), f.head())
	}
	if a.GetManifest().GetGeneration() != gen {
		t.Fatalf("the attempt's reference moved: %v", a.GetManifest())
	}
}

// The recorded generation is gone (deleted, or replaced by other bytes):
// refused the same way; the live object is never read.
func TestManifestGoneSinceClassificationIsRefused(t *testing.T) {
	for name, mutate := range map[string]func(f *fixture, object string){
		"deleted": func(f *fixture, object string) {
			if err := f.artifacts.Delete(f.ctx, object, 0); err != nil {
				f.t.Fatal(err)
			}
		},
		"replaced by other bytes": func(f *fixture, object string) {
			_, gen, _ := f.artifacts.Get(f.ctx, object)
			if _, err := f.artifacts.Put(f.ctx, object, []byte(`{"epoch":1,"outcome":"succeeded","artifact":{}}`), gen); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
			mutate(f, credentials.ManifestObject("item-a", 1))

			// Act
			f.pass(name)

			// Assert
			a := f.item().GetAttempts()[0]
			if a.GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE || !strings.HasPrefix(a.GetReason(), string(publisher.ReasonManifestReplaced)) {
				t.Fatalf("%s: attempt %v", name, a)
			}
			if len(f.intents()) != 0 || f.head() != "" {
				t.Fatalf("%s: intents %d head %q", name, len(f.intents()), f.head())
			}
		})
	}
}

// A succeeded attempt that records no manifest reference, or one for
// another object, gives P1 nothing to read by: refused, never read latest.
func TestUnboundManifestReferenceIsRefused(t *testing.T) {
	for name, ref := range map[string]*factoryv1.ObjectRef{
		"absent":       nil,
		"other object": {Object: "attempts/item-a/2/manifest.json", Generation: 1, Sha256: strings.Repeat("0", 64)},
		"generation 0": {Object: "attempts/item-a/1/manifest.json", Generation: 0, Sha256: strings.Repeat("0", 64)},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.workAttempt(1, f.base, changed(map[string]github.File{"pkg/a.go": {Content: "v1\n"}}))
			item := f.item()
			item.GetAttempts()[0].Manifest = ref
			f.write(itemName, item)

			// Act
			f.pass(name)

			// Assert
			a := f.item().GetAttempts()[0]
			if a.GetOutcome() != factoryv1.Attempt_OUTCOME_SEMANTIC_FAILURE || !strings.HasPrefix(a.GetReason(), string(publisher.ReasonManifestUnbound)) {
				t.Fatalf("%s: attempt %v", name, a)
			}
			if len(f.intents()) != 0 || f.head() != "" {
				t.Fatalf("%s: intents %d head %q", name, len(f.intents()), f.head())
			}
		})
	}
}

// The critic's manifest is read the same way: rewritten with the same
// bytes after classification, the review attempt fails as a rejected
// manifest and no receipt is recorded.
func TestReviewManifestRewrittenAfterClassificationIsRefused(t *testing.T) {
	// Arrange
	f := newFixture(t)
	head := f.reviewing()
	f.criticManifest(2, f.reviewManifest(2, head))
	name := credentials.ManifestObject(credentials.ItemID(itemName), 2)
	data, gen, err := f.artifacts.Get(f.ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.artifacts.Put(f.ctx, name, data, gen); err != nil {
		t.Fatal(err)
	}

	// Act
	f.pass("review manifest rewritten")

	// Assert
	item := f.item()
	a := item.GetAttempts()[len(item.GetAttempts())-1]
	if a.GetKind() != factoryv1.Attempt_KIND_REVIEW || a.GetOutcome() != factoryv1.Attempt_OUTCOME_INFRA_FAILURE || !strings.Contains(a.GetReason(), string(publisher.ReasonManifestReplaced)) {
		t.Fatalf("review attempt %v", a)
	}
	if item.GetState() == factoryv1.Item_STATE_READY || item.GetReadySha() != "" {
		t.Fatalf("became ready on a rewritten review manifest: %s %q", item.GetState(), item.GetReadySha())
	}
}
