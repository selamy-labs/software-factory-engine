package batch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	batchapi "cloud.google.com/go/batch/apiv1"
	"cloud.google.com/go/batch/apiv1/batchpb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

const gcpTestImage = "us-central1-docker.pkg.dev/p/r/worker@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func gcpSpec() JobSpec {
	return JobSpec{
		JobID: "item-a-1", Item: "item-a", Epoch: 1, Kind: factoryv1.Attempt_KIND_REVIEW,
		MachineType: "e2-standard-4", BootDiskGB: 50, RunBound: time.Hour, Image: gcpTestImage,
		Network: "net", Subnet: "sub", ServiceAccount: "worker@p.iam.gserviceaccount.com",
		Env: map[string]string{EnvRequestURL: "u", EnvRequestSHA256: "d", EnvCredentialsURL: "c"},
	}
}

// fakeAPI stands in for *batchapi.Client. It records the last create
// request and answers from a scripted job or error.
type fakeAPI struct {
	created   *batchpb.CreateJobRequest
	createErr error
	job       *batchpb.Job
	getErr    error
	cancelErr error
	deleteErr error
	deleted   string
	cancelled string
}

func (f *fakeAPI) CreateJob(_ context.Context, req *batchpb.CreateJobRequest, _ ...gax.CallOption) (*batchpb.Job, error) {
	f.created = req
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &batchpb.Job{Name: req.GetParent() + "/jobs/" + req.GetJobId()}, nil
}

func (f *fakeAPI) GetJob(_ context.Context, _ *batchpb.GetJobRequest, _ ...gax.CallOption) (*batchpb.Job, error) {
	return f.job, f.getErr
}

func (f *fakeAPI) CancelJob(_ context.Context, req *batchpb.CancelJobRequest, _ ...gax.CallOption) (*batchapi.CancelJobOperation, error) {
	f.cancelled = req.GetName()
	return nil, f.cancelErr
}

func (f *fakeAPI) DeleteJob(_ context.Context, req *batchpb.DeleteJobRequest, _ ...gax.CallOption) (*batchapi.DeleteJobOperation, error) {
	f.deleted = req.GetName()
	return nil, f.deleteErr
}

func TestGCPCreateRendersTheContract(t *testing.T) {
	// Arrange
	api := &fakeAPI{}
	g := newGCP(api, "p", "us-central1")
	// Act
	ref, err := g.Create(context.Background(), gcpSpec())
	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if ref.JobID != "item-a-1" || ref.Name != "projects/p/locations/us-central1/jobs/item-a-1" {
		t.Fatalf("ref %+v", ref)
	}
	job := api.created.GetJob()
	task := job.GetTaskGroups()[0].GetTaskSpec()
	switch {
	case api.created.GetJobId() != "item-a-1" || api.created.GetParent() != "projects/p/locations/us-central1":
		t.Fatalf("request %+v", api.created)
	case task.GetMaxRetryCount() != 0 || task.GetMaxRunDuration().AsDuration() != time.Hour:
		t.Fatalf("task %+v: retries must be 0 and maxRunDuration the run bound", task)
	case task.GetRunnables()[0].GetContainer().GetImageUri() != gcpTestImage:
		t.Fatalf("image %q", task.GetRunnables()[0].GetContainer().GetImageUri())
	case task.GetEnvironment().GetVariables()[EnvCredentialsURL] != "c":
		t.Fatalf("env %v", task.GetEnvironment().GetVariables())
	case job.GetLabels()[LabelItem] != "item-a" || job.GetLabels()[LabelEpoch] != "1" || job.GetLabels()[LabelKind] != "review":
		t.Fatalf("labels %v", job.GetLabels())
	}
	policy := job.GetAllocationPolicy()
	nic := policy.GetNetwork().GetNetworkInterfaces()[0]
	instance := policy.GetInstances()[0].GetPolicy()
	switch {
	case nic.GetNetwork() != "projects/p/global/networks/net" || nic.GetSubnetwork() != "projects/p/regions/us-central1/subnetworks/sub" || !nic.GetNoExternalIpAddress():
		t.Fatalf("network %+v", nic)
	case instance.GetMachineType() != "e2-standard-4" || instance.GetBootDisk().GetSizeGb() != 50:
		t.Fatalf("instance %+v", instance)
	case policy.GetServiceAccount().GetEmail() != "worker@p.iam.gserviceaccount.com":
		t.Fatalf("service account %+v", policy.GetServiceAccount())
	}
}

func TestGCPCreateErrorMapping(t *testing.T) {
	// Arrange
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"already exists adopts", status.Error(codes.AlreadyExists, "dup"), nil},
		{"quota", status.Error(codes.ResourceExhausted, "quota"), ErrQuota},
		{"deadline", status.Error(codes.DeadlineExceeded, "slow"), ErrUnknownOutcome},
		{"unavailable", status.Error(codes.Unavailable, "down"), ErrUnknownOutcome},
		{"context deadline", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), ErrUnknownOutcome},
		{"other", errors.New("boom"), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newGCP(&fakeAPI{createErr: c.err}, "p", "r")
			// Act
			ref, err := g.Create(context.Background(), gcpSpec())
			// Assert
			switch {
			case c.want != nil && !errors.Is(err, c.want):
				t.Fatalf("err = %v, want %v", err, c.want)
			case c.name == "already exists adopts" && (err != nil || ref.Name != "projects/p/locations/r/jobs/item-a-1" || !ref.Existed):
				t.Fatalf("adopt: ref %+v err %v", ref, err)
			case c.name == "other" && (err == nil || errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrQuota)):
				t.Fatalf("unknown error must stay unclassified: %v", err)
			}
		})
	}
	// An invalid spec never reaches the API.
	api := &fakeAPI{}
	bad := gcpSpec()
	bad.MaxRetryCount = 1
	if _, err := newGCP(api, "p", "r").Create(context.Background(), bad); !errors.Is(err, ErrInvalidSpec) || api.created != nil {
		t.Fatalf("invalid spec: err %v created %v", err, api.created)
	}
}

func TestGCPGetProjectsStatus(t *testing.T) {
	// Arrange
	created := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	api := &fakeAPI{job: &batchpb.Job{
		Labels:     map[string]string{LabelItem: "item-a", LabelEpoch: "1"},
		CreateTime: timestamppb.New(created),
		UpdateTime: timestamppb.New(created.Add(30 * time.Minute)),
		TaskGroups: []*batchpb.TaskGroup{{TaskSpec: &batchpb.TaskSpec{Environment: &batchpb.Environment{
			Variables: map[string]string{EnvRequestSHA256: "request-digest"},
		}}}},
		Status: &batchpb.JobStatus{
			State: batchpb.JobStatus_FAILED,
			StatusEvents: []*batchpb.StatusEvent{
				{Description: "Job state is set from QUEUED to SCHEDULED", EventTime: timestamppb.New(created.Add(time.Minute))},
				{Description: "Job state is set from SCHEDULED to RUNNING", EventTime: timestamppb.New(created.Add(2 * time.Minute))},
				{Description: "Job state is set from RUNNING to FAILED", EventTime: timestamppb.New(created.Add(30 * time.Minute))},
			},
		},
	}}
	// Act
	st, err := newGCP(api, "p", "r").Get(context.Background(), "item-a-1")
	// Assert
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case st.State != StateFailed || st.JobID != "item-a-1":
		t.Fatalf("status %+v", st)
	case st.CreateTime != created || st.StartTime != created.Add(2*time.Minute) || st.EndTime != created.Add(30*time.Minute):
		t.Fatalf("times %+v", st)
	case st.Reason != "Job state is set from RUNNING to FAILED" || st.Labels[LabelItem] != "item-a":
		t.Fatalf("reason/labels %+v", st)
	case st.RequestSHA256 != "request-digest":
		t.Fatalf("request digest %q", st.RequestSHA256)
	}
	// Every v1 state maps; an empty job has zero times and no state.
	for v1 := range stateMap {
		if _, ok := stateMap[v1]; !ok {
			t.Fatalf("%v unmapped", v1)
		}
	}
	empty := statusFromJob("x", &batchpb.Job{})
	if empty.State != StateUnspecified || !empty.CreateTime.IsZero() || !empty.EndTime.IsZero() || empty.RequestSHA256 != "" {
		t.Fatalf("empty job status %+v", empty)
	}
	if _, err := newGCP(&fakeAPI{getErr: status.Error(codes.NotFound, "gone")}, "p", "r").Get(context.Background(), "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("not found: %v", err)
	}
}

func TestGCPCancelAndDelete(t *testing.T) {
	// Arrange
	live := &batchpb.Job{Status: &batchpb.JobStatus{State: batchpb.JobStatus_RUNNING}}
	done := &batchpb.Job{Status: &batchpb.JobStatus{State: batchpb.JobStatus_CANCELLED}}
	ctx := context.Background()
	t.Run("cancel", func(t *testing.T) {
		api := &fakeAPI{job: live}
		g := newGCP(api, "p", "r")
		// Act
		err := g.Cancel(ctx, "item-a-1")
		api.cancelErr = status.Error(codes.FailedPrecondition, "already terminal")
		terminal := g.Cancel(ctx, "item-a-1")
		api.cancelErr = status.Error(codes.NotFound, "gone")
		missing := g.Cancel(ctx, "item-a-1")
		// Assert
		if err != nil || api.cancelled != "projects/p/locations/r/jobs/item-a-1" {
			t.Fatalf("cancel: %v %q", err, api.cancelled)
		}
		if terminal != nil || !errors.Is(missing, ErrNotFound) {
			t.Fatalf("terminal %v missing %v", terminal, missing)
		}
	})
	t.Run("delete", func(t *testing.T) {
		api := &fakeAPI{job: live}
		g := newGCP(api, "p", "r")
		// Act
		notTerminal := g.Delete(ctx, "item-a-1")
		deletedWhileLive := api.deleted
		api.job = done
		ok := g.Delete(ctx, "item-a-1")
		api.deleteErr = errors.New("boom")
		failed := g.Delete(ctx, "item-a-1")
		api.getErr = status.Error(codes.NotFound, "gone")
		missing := g.Delete(ctx, "item-a-1")
		// Assert
		if !errors.Is(notTerminal, ErrNotTerminal) || deletedWhileLive != "" {
			t.Fatalf("live delete: %v deleted=%q", notTerminal, deletedWhileLive)
		}
		if ok != nil || api.deleted != "projects/p/locations/r/jobs/item-a-1" {
			t.Fatalf("terminal delete: %v deleted=%q", ok, api.deleted)
		}
		if failed == nil || !errors.Is(missing, ErrNotFound) {
			t.Fatalf("failed %v missing %v", failed, missing)
		}
	})
}

// The adapter against the real Batch API: creates a tiny job in
// FACTORY_BATCH_TEST_PROJECT, observes it, cancels it and deletes it. CI
// has no credential and skips. The job runs the public busybox image so
// the test needs no worker image; the digest below is busybox 1.36.1.
func TestGCPAgainstProject(t *testing.T) {
	project := os.Getenv("FACTORY_BATCH_TEST_PROJECT")
	if project == "" {
		t.Skip("set FACTORY_BATCH_TEST_PROJECT (and ADC with batch.jobsEditor) to run the Batch adapter against the real API")
	}
	region := os.Getenv("FACTORY_BATCH_TEST_REGION")
	if region == "" {
		region = "us-central1"
	}
	ctx := context.Background()
	client, err := batchapi.NewClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	g := NewGCP(client, project, region)
	spec := gcpSpec()
	spec.JobID = fmt.Sprintf("contract-test-%d", time.Now().UnixNano())
	spec.Image = os.Getenv("FACTORY_BATCH_TEST_IMAGE")
	spec.Network = os.Getenv("FACTORY_BATCH_TEST_NETWORK")
	spec.Subnet = os.Getenv("FACTORY_BATCH_TEST_SUBNET")
	spec.ServiceAccount = os.Getenv("FACTORY_BATCH_TEST_SERVICE_ACCOUNT")
	// Act
	first, err := g.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	second, err := g.Create(ctx, spec)
	// Assert: deterministic ID semantics (F06 D evidence).
	if err != nil || first.JobID != second.JobID {
		t.Fatalf("second create: %+v %v", second, err)
	}
	if err := g.Cancel(ctx, spec.JobID); err != nil {
		t.Fatal(err)
	}
	for {
		st, err := g.Get(ctx, spec.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if st.State.Terminal() {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if err := g.Delete(ctx, spec.JobID); err != nil {
		t.Fatal(err)
	}
}

// contractAPI implements an offline, stateful subset of the Batch API.
type contractAPI struct {
	jobs map[string]*batchpb.Job
}

func (a *contractAPI) CreateJob(_ context.Context, req *batchpb.CreateJobRequest, _ ...gax.CallOption) (*batchpb.Job, error) {
	name := req.GetParent() + "/jobs/" + req.GetJobId()
	if _, ok := a.jobs[name]; ok {
		return nil, status.Error(codes.AlreadyExists, "exists")
	}
	job := req.GetJob()
	job.Name = name
	job.CreateTime = timestamppb.Now()
	job.Status = &batchpb.JobStatus{State: batchpb.JobStatus_QUEUED}
	a.jobs[name] = job
	return job, nil
}

func (a *contractAPI) GetJob(_ context.Context, req *batchpb.GetJobRequest, _ ...gax.CallOption) (*batchpb.Job, error) {
	job, ok := a.jobs[req.GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "missing")
	}
	return job, nil
}

func (a *contractAPI) CancelJob(_ context.Context, req *batchpb.CancelJobRequest, _ ...gax.CallOption) (*batchapi.CancelJobOperation, error) {
	job, ok := a.jobs[req.GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "missing")
	}
	job.Status.State = batchpb.JobStatus_CANCELLED
	job.UpdateTime = timestamppb.Now()
	return nil, nil
}

func (a *contractAPI) DeleteJob(_ context.Context, req *batchpb.DeleteJobRequest, _ ...gax.CallOption) (*batchapi.DeleteJobOperation, error) {
	if _, ok := a.jobs[req.GetName()]; !ok {
		return nil, status.Error(codes.NotFound, "missing")
	}
	delete(a.jobs, req.GetName())
	return nil, nil
}
