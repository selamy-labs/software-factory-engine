package intake

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

var errInjected = errors.New("injected storage failure")

type keyedFaultStore struct {
	store.Store
	get, put, delete string
}

func (s keyedFaultStore) Get(ctx context.Context, name string) ([]byte, int64, error) {
	if name == s.get {
		return nil, 0, errInjected
	}
	return s.Store.Get(ctx, name)
}
func (s keyedFaultStore) Put(ctx context.Context, name string, data []byte, generation int64) (int64, error) {
	if name == s.put {
		return 0, errInjected
	}
	return s.Store.Put(ctx, name, data, generation)
}
func (s keyedFaultStore) Delete(ctx context.Context, name string, generation int64) error {
	if name == s.delete {
		return errInjected
	}
	return s.Store.Delete(ctx, name, generation)
}

func TestKeyedCleanupPropagatesStorageFailures(t *testing.T) {
	for _, operation := range []string{"get-index", "delete-index", "get-spec", "delete-spec"} {
		t.Run(operation, func(t *testing.T) {
			// Arrange
			ctx := context.Background()
			memory := store.NewMemory()
			item := &factoryv1.Item{Name: "items/a", Request: &factoryv1.IntakeRequest{Repository: "owner/repo", IssueNumber: 1}}
			index, spec := IndexName("owner", "repo", 1), SpecName(item.GetName())
			if _, err := memory.Put(ctx, index, []byte(item.GetName()), 0); err != nil {
				t.Fatal(err)
			}
			if _, err := memory.Put(ctx, spec, []byte("spec"), 0); err != nil {
				t.Fatal(err)
			}
			fault := keyedFaultStore{Store: memory}
			switch operation {
			case "get-index":
				fault.get = index
			case "delete-index":
				fault.delete = index
			case "get-spec":
				fault.get = spec
			case "delete-spec":
				fault.delete = spec
			}
			// Act
			err := cleanupKeyed(ctx, fault, item)
			// Assert
			if !errors.Is(err, errInjected) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestResumeRejectionPropagatesDecisionWriteFailure(t *testing.T) {
	// Arrange
	data, err := proto.Marshal(&factoryv1.IntakeDecision{Outcome: factoryv1.IntakeDecision_OUTCOME_REJECTED})
	if err != nil {
		t.Fatal(err)
	}
	fault := keyedFaultStore{Store: store.NewMemory(), put: DecisionName("a")}
	// Act
	_, _, err = resumeRejection(context.Background(), &factoryv1.IntakeReservation{ItemId: "a", Rejection: data}, fault)
	// Assert
	if !errors.Is(err, errInjected) {
		t.Fatalf("error=%v", err)
	}
}

func TestActivateKeyedPropagatesPilotReadFailure(t *testing.T) {
	// Arrange
	fault := keyedFaultStore{Store: store.NewMemory(), get: PilotStateName}
	// Act
	err := activateKeyed(context.Background(), fault, DefaultConfig(), "items/a")
	// Assert
	if !errors.Is(err, errInjected) {
		t.Fatalf("error=%v", err)
	}
}

func TestFinishAdmissionRefusesInvalidRepository(t *testing.T) {
	// Arrange
	item := &factoryv1.Item{Name: "items/a", Request: &factoryv1.IntakeRequest{Repository: "invalid"}}
	// Act
	_, _, err := finishAdmission(context.Background(), &factoryv1.IntakeReservation{ItemId: "a"}, DefaultConfig(), store.NewMemory(), item)
	// Assert
	if err == nil {
		t.Fatal("invalid repository accepted")
	}
}

func TestResumeDecisionRejectsCorruptDecision(t *testing.T) {
	// Arrange
	item := &factoryv1.Item{Name: "items/a"}
	// Act
	_, _, err := resumeDecision(context.Background(), store.NewMemory(), item, []byte{0xff})
	// Assert
	if err == nil {
		t.Fatal("corrupt decision accepted")
	}
}

func TestActivateKeyedIsIdempotentForCurrentItem(t *testing.T) {
	// Arrange
	s := store.NewMemory()
	data, err := proto.Marshal(&factoryv1.PilotState{ActiveItem: "items/a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), PilotStateName, data, 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err = activateKeyed(context.Background(), s, DefaultConfig(), "items/a")
	// Assert
	if err != nil {
		t.Fatal(err)
	}
}

func TestKeyedIndexRejectsAnotherItem(t *testing.T) {
	// Arrange
	s := store.NewMemory()
	if _, err := s.Put(context.Background(), "index", []byte("items/other"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err := createKeyedIndex(context.Background(), s, "index", "items/a")
	// Assert
	if !errors.Is(err, errIndexExists) {
		t.Fatalf("error=%v", err)
	}
}

func TestKeyedCleanupRejectsInvalidRepository(t *testing.T) {
	// Arrange
	item := &factoryv1.Item{Name: "items/a", Request: &factoryv1.IntakeRequest{Repository: "invalid"}}
	// Act
	err := cleanupKeyed(context.Background(), store.NewMemory(), item)
	// Assert
	if err == nil {
		t.Fatal("invalid repository accepted")
	}
}

func TestResumeAdmissionRefusesDamagedReservation(t *testing.T) {
	cases := []struct {
		name        string
		reservation *factoryv1.IntakeReservation
	}{
		{"invalid item id", &factoryv1.IntakeReservation{ItemId: "INVALID"}},
		{"invalid item payload", &factoryv1.IntakeReservation{ItemId: "a", Item: []byte{0xff}}},
		{"mismatched item", &factoryv1.IntakeReservation{ItemId: "a"}},
		{"invalid rejection", &factoryv1.IntakeReservation{ItemId: "a", Rejection: []byte{0xff}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			s := store.NewMemory()
			// Act
			_, _, err := resumeAdmission(context.Background(), tc.reservation, DefaultConfig(), s)
			// Assert
			if err == nil {
				t.Fatal("damaged reservation accepted")
			}
		})
	}
}

func TestCreateOrVerifyRejectsDifferentExistingBytes(t *testing.T) {
	// Arrange
	s := store.NewMemory()
	if _, err := s.Put(context.Background(), "record", []byte("first"), 0); err != nil {
		t.Fatal(err)
	}
	// Act
	err := createOrVerify(context.Background(), s, "record", []byte("different"))
	// Assert
	if err == nil || !strings.Contains(err.Error(), "existing object differs") {
		t.Fatalf("error=%v", err)
	}
}

func TestResumeDecisionRejectsMismatchedAdmittedItem(t *testing.T) {
	// Arrange
	data, err := proto.Marshal(&factoryv1.IntakeDecision{Outcome: factoryv1.IntakeDecision_OUTCOME_ADMITTED, Item: "items/other"})
	if err != nil {
		t.Fatal(err)
	}
	// Act
	_, _, err = resumeDecision(context.Background(), store.NewMemory(), &factoryv1.Item{Name: "items/a"}, data)
	// Assert
	if err == nil {
		t.Fatal("mismatched decision accepted")
	}
}

func TestDeleteIfPresentIgnoresMissingObject(t *testing.T) {
	// Arrange
	s := store.NewMemory()
	// Act
	err := deleteIfPresent(context.Background(), s, "missing")
	// Assert
	if err != nil {
		t.Fatalf("error=%v", err)
	}
}
