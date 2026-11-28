package controller_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
	"github.com/selamy-labs/software-factory-engine/internal/controller"
	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// P1 binding: the attempt the controller settles records the manifest
// object it classified by name, exact generation and digest of those bytes,
// so the publisher can read exactly them.
func TestSettleBindsTheManifestGenerationItClassified(t *testing.T) {
	// Arrange: the worker uploads a manifest, then rewrites it once with the
	// same bytes before the job ends; the live generation is the one read.
	f := newFixture(t)
	f.admit("item-a")
	f.claim()
	f.manifest("item-a", 1, controller.ManifestOutcomeSucceeded, "", "")
	f.manifest("item-a", 1, controller.ManifestOutcomeSucceeded, "", "")
	name := credentials.ManifestObject("item-a", 1)
	data, gen, err := f.artifacts.Get(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	f.jobs.SetState("item-a-1", batch.StateSucceeded, "")

	// Act
	obs := f.observe("item-a")

	// Assert
	if obs == nil || obs.Outcome != factoryv1.Attempt_OUTCOME_SUCCEEDED {
		t.Fatalf("observation %+v", obs)
	}
	ref := f.item("item-a").GetAttempts()[0].GetManifest()
	if ref.GetObject() != name || ref.GetGeneration() != gen || ref.GetSha256() != hex.EncodeToString(sum[:]) {
		t.Fatalf("bound %v; want %s generation %d digest %x", ref, name, gen, sum)
	}
	if gen < 2 {
		t.Fatalf("the rewrite did not advance the generation: %d", gen)
	}
	f.assertGlobals()
}

// A manifest stamped with another epoch is ignored (I2), so nothing is
// bound: the attempt records no reference and the publisher will refuse it
// rather than read whatever is live.
func TestSettleBindsNothingForAForeignOrAbsentManifest(t *testing.T) {
	for name, upload := range map[string]func(f *fixture){
		"absent": func(*fixture) {},
		"foreign epoch": func(f *fixture) {
			// Epoch-2 bytes under the epoch-1 name.
			object := credentials.ManifestObject("item-a", 1)
			if _, err := f.artifacts.Put(context.Background(), object, []byte(`{"epoch":2,"outcome":"succeeded"}`), 0); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Arrange
			f := newFixture(t)
			f.admit("item-a")
			f.claim()
			upload(f)
			f.jobs.SetState("item-a-1", batch.StateSucceeded, "")

			// Act
			f.observe("item-a")

			// Assert
			if ref := f.item("item-a").GetAttempts()[0].GetManifest(); ref != nil {
				t.Fatalf("%s: bound %v; want nothing", name, ref)
			}
		})
	}
}
