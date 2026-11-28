package batch

import "cloud.google.com/go/batch/apiv1/batchpb"

// NewContractGCP exposes the adapter only to its external contract tests.
func NewContractGCP() *GCP {
	return newGCP(&contractAPI{jobs: make(map[string]*batchpb.Job)}, "contract-project", "region")
}
