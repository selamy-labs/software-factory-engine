package batch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	batchapi "cloud.google.com/go/batch/apiv1"
	"cloud.google.com/go/batch/apiv1/batchpb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// gcpAPI is the slice of *batchapi.Client the adapter uses. The adapter
// never waits on the cancel and delete operations: the controller observes
// the job's state by polling Get, and a job still being deleted keeps its
// ID until the operation ends (DELETION_IN_PROGRESS), which the controller
// handles by never reusing an epoch it retired and by adopting only a live
// job carrying its own request digest. Tests can stand in a fake that
// returns nil operations.
type gcpAPI interface {
	CreateJob(ctx context.Context, req *batchpb.CreateJobRequest, opts ...gax.CallOption) (*batchpb.Job, error)
	GetJob(ctx context.Context, req *batchpb.GetJobRequest, opts ...gax.CallOption) (*batchpb.Job, error)
	CancelJob(ctx context.Context, req *batchpb.CancelJobRequest, opts ...gax.CallOption) (*batchapi.CancelJobOperation, error)
	DeleteJob(ctx context.Context, req *batchpb.DeleteJobRequest, opts ...gax.CallOption) (*batchapi.DeleteJobOperation, error)
}

// GCP is the Jobs adapter over the Cloud Batch v1 API.
type GCP struct {
	api     gcpAPI
	project string
	region  string
}

// NewGCP wraps a Batch client for one project and region. The client is
// constructed by the caller (batchapi.NewClient) so credentials stay out of
// this package.
func NewGCP(client *batchapi.Client, project, region string) *GCP {
	return newGCP(client, project, region)
}

func newGCP(api gcpAPI, project, region string) *GCP {
	return &GCP{api: api, project: project, region: region}
}

func (g *GCP) parent() string {
	return fmt.Sprintf("projects/%s/locations/%s", g.project, g.region)
}

func (g *GCP) jobName(id string) string { return g.parent() + "/jobs/" + id }

// Create implements Jobs. An AlreadyExists answer (Batch's response to a
// repeated deterministic job ID) returns the existing job's ref with
// Existed set; the caller reads it back to decide whether to adopt it.
func (g *GCP) Create(ctx context.Context, spec JobSpec) (JobRef, error) {
	if err := spec.Validate(); err != nil {
		return JobRef{}, err
	}
	job, err := g.api.CreateJob(ctx, &batchpb.CreateJobRequest{
		Parent: g.parent(),
		JobId:  spec.JobID,
		Job:    buildJob(spec, g.network(spec)),
	})
	switch {
	case err == nil:
		return JobRef{JobID: spec.JobID, Name: job.GetName()}, nil
	case status.Code(err) == codes.AlreadyExists:
		return JobRef{JobID: spec.JobID, Name: g.jobName(spec.JobID), Existed: true}, nil
	}
	return JobRef{}, mapError(err, spec.JobID)
}

// network renders the VPC and subnet as the full resource names Batch
// expects when the profile gives bare names.
func (g *GCP) network(spec JobSpec) *batchpb.AllocationPolicy_NetworkInterface {
	return &batchpb.AllocationPolicy_NetworkInterface{
		Network:             fmt.Sprintf("projects/%s/global/networks/%s", g.project, spec.Network),
		Subnetwork:          fmt.Sprintf("projects/%s/regions/%s/subnetworks/%s", g.project, g.region, spec.Subnet),
		NoExternalIpAddress: true,
	}
}

// buildJob is the pure rendering of a spec into the v1 job message:
// one task, one runnable (the worker image by digest), maxRetryCount 0,
// maxRunDuration from the run bound, the three env variables, labels
// {item, epoch, kind}, no external IP.
func buildJob(spec JobSpec, nic *batchpb.AllocationPolicy_NetworkInterface) *batchpb.Job {
	return &batchpb.Job{
		TaskGroups: []*batchpb.TaskGroup{{
			TaskCount:   1,
			Parallelism: 1,
			TaskSpec: &batchpb.TaskSpec{
				MaxRetryCount:  0,
				MaxRunDuration: durationpb.New(spec.RunBound),
				Runnables: []*batchpb.Runnable{{
					Executable: &batchpb.Runnable_Container_{Container: &batchpb.Runnable_Container{
						ImageUri: spec.Image,
					}},
				}},
				Environment: &batchpb.Environment{Variables: copyEnv(spec.Env)},
			},
		}},
		AllocationPolicy: &batchpb.AllocationPolicy{
			Instances: []*batchpb.AllocationPolicy_InstancePolicyOrTemplate{{
				PolicyTemplate: &batchpb.AllocationPolicy_InstancePolicyOrTemplate_Policy{
					Policy: &batchpb.AllocationPolicy_InstancePolicy{
						MachineType:       spec.MachineType,
						ProvisioningModel: batchpb.AllocationPolicy_STANDARD,
						BootDisk:          &batchpb.AllocationPolicy_Disk{Type: "pd-balanced", SizeGb: int64(spec.BootDiskGB)},
					},
				},
			}},
			ServiceAccount: &batchpb.ServiceAccount{Email: spec.ServiceAccount},
			Network:        &batchpb.AllocationPolicy_NetworkPolicy{NetworkInterfaces: []*batchpb.AllocationPolicy_NetworkInterface{nic}},
			Labels:         spec.Labels(),
		},
		Labels:     spec.Labels(),
		LogsPolicy: &batchpb.LogsPolicy{Destination: batchpb.LogsPolicy_CLOUD_LOGGING},
	}
}

func copyEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

// Get implements Jobs.
func (g *GCP) Get(ctx context.Context, jobID string) (JobStatus, error) {
	job, err := g.api.GetJob(ctx, &batchpb.GetJobRequest{Name: g.jobName(jobID)})
	if err != nil {
		return JobStatus{}, mapError(err, jobID)
	}
	return statusFromJob(jobID, job), nil
}

// Cancel implements Jobs. A terminal job is left alone (Batch refuses to
// cancel one, FailedPrecondition).
func (g *GCP) Cancel(ctx context.Context, jobID string) error {
	_, err := g.api.CancelJob(ctx, &batchpb.CancelJobRequest{Name: g.jobName(jobID)})
	if status.Code(err) == codes.FailedPrecondition {
		return nil
	}
	return mapError(err, jobID)
}

// Delete implements Jobs. The adapter re-reads the job first so that a live
// job is never deleted through this port (the controller deletes only after
// the terminal observation).
func (g *GCP) Delete(ctx context.Context, jobID string) error {
	current, err := g.Get(ctx, jobID)
	if err != nil {
		return err
	}
	if !current.State.Terminal() {
		return fmt.Errorf("%w: %s is %s", ErrNotTerminal, jobID, current.State)
	}
	_, err = g.api.DeleteJob(ctx, &batchpb.DeleteJobRequest{Name: g.jobName(jobID), Reason: "terminal observation recorded"})
	return mapError(err, jobID)
}

// stateMap is the v1 state vocabulary onto the port's.
var stateMap = map[batchpb.JobStatus_State]State{
	batchpb.JobStatus_QUEUED:                   StateQueued,
	batchpb.JobStatus_SCHEDULED:                StateQueued,
	batchpb.JobStatus_RUNNING:                  StateRunning,
	batchpb.JobStatus_SUCCEEDED:                StateSucceeded,
	batchpb.JobStatus_FAILED:                   StateFailed,
	batchpb.JobStatus_CANCELLATION_IN_PROGRESS: StateCancelling,
	batchpb.JobStatus_CANCELLED:                StateCancelled,
	batchpb.JobStatus_DELETION_IN_PROGRESS:     StateDeleting,
}

// statusFromJob is the pure projection of a v1 job onto JobStatus. The
// start time is the first status event that moved the job to RUNNING; the
// end time is the job's update time once terminal; the reason is the last
// event's description.
func statusFromJob(jobID string, job *batchpb.Job) JobStatus {
	st := JobStatus{
		JobID:         jobID,
		State:         stateMap[job.GetStatus().GetState()],
		Labels:        copyEnv(job.GetLabels()),
		CreateTime:    job.GetCreateTime().AsTime(),
		RequestSHA256: requestDigest(job),
	}
	if job.GetCreateTime() == nil {
		st.CreateTime = time.Time{}
	}
	events := job.GetStatus().GetStatusEvents()
	for _, ev := range events {
		if strings.Contains(ev.GetDescription(), "to RUNNING") && ev.GetEventTime() != nil {
			st.StartTime = ev.GetEventTime().AsTime()
			break
		}
	}
	if n := len(events); n > 0 {
		st.Reason = events[n-1].GetDescription()
	}
	if st.State.Terminal() && job.GetUpdateTime() != nil {
		st.EndTime = job.GetUpdateTime().AsTime()
	}
	return st
}

// requestDigest is the FACTORY_REQUEST_SHA256 the job's single task group
// carries; empty when the job has none.
func requestDigest(job *batchpb.Job) string {
	for _, group := range job.GetTaskGroups() {
		if v := group.GetTaskSpec().GetEnvironment().GetVariables()[EnvRequestSHA256]; v != "" {
			return v
		}
	}
	return ""
}

// mapError maps a transport error onto the port's errors.
func mapError(err error, jobID string) error {
	if err == nil {
		return nil
	}
	switch status.Code(err) {
	case codes.NotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, jobID)
	case codes.ResourceExhausted:
		return fmt.Errorf("%w: %s: %v", ErrQuota, jobID, err)
	case codes.DeadlineExceeded, codes.Unavailable:
		return fmt.Errorf("%w: %s: %v", ErrUnknownOutcome, jobID, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s: %v", ErrUnknownOutcome, jobID, err)
	}
	return fmt.Errorf("batch: %s: %w", jobID, err)
}
