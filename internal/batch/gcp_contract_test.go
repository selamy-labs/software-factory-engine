package batch_test

import (
	"context"
	"testing"

	"github.com/selamy-labs/software-factory-engine/internal/batch"
)

func TestGCPContract(t *testing.T) {
	RunContractTests(t,
		func(*testing.T) batch.Jobs { return batch.NewContractGCP() },
		func(ctx context.Context, jobs batch.Jobs, id string) {
			if err := jobs.Cancel(ctx, id); err != nil {
				t.Errorf("settle: %v", err)
			}
		})
}
