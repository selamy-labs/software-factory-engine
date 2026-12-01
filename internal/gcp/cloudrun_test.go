package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

func TestCloudRunJobsRunJobShapesRequestAndReturnsOperation(t *testing.T) {
	// Arrange
	srv, rec := serve(t, http.StatusOK, `{"name":"projects/example-project/locations/us-central1/operations/op-1"}`)
	client := &CloudRunJobs{Tokens: tokens{value: "ya29.test"}, Base: srv.URL, HTTP: srv.Client()}
	job := "projects/example-project/locations/us-central1/jobs/factory-recording-publisher"
	args := []string{"example-org/example-repo", "7", "98901", "2"}

	// Act
	op, err := client.RunJob(context.Background(), job, args)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if op != "projects/example-project/locations/us-central1/operations/op-1" {
		t.Fatalf("op = %q", op)
	}
	if rec.Method != http.MethodPost || rec.Path != "/v2/"+job+":run" || rec.Auth != "Bearer ya29.test" || rec.ContentType != "application/json" {
		t.Fatalf("unexpected request: %+v", rec)
	}
	var body struct {
		Overrides struct {
			ContainerOverrides []struct {
				Args []string `json:"args"`
			} `json:"containerOverrides"`
		} `json:"overrides"`
	}
	if err := json.Unmarshal(rec.Body, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Overrides.ContainerOverrides) != 1 || !reflect.DeepEqual(body.Overrides.ContainerOverrides[0].Args, args) {
		t.Fatalf("unexpected body: %s", rec.Body)
	}
}

func TestCloudRunJobsRunJobRejectsInvalidDepsInputsAndErrors(t *testing.T) {
	validJob := "projects/example-project/locations/us-central1/jobs/factory-recording-publisher"

	var nilClient *CloudRunJobs
	if _, err := nilClient.RunJob(context.Background(), validJob, nil); !errors.Is(err, ErrInvalidDeps) {
		t.Fatalf("nil client err = %v", err)
	}
	if _, err := (&CloudRunJobs{}).RunJob(context.Background(), validJob, nil); !errors.Is(err, ErrInvalidDeps) {
		t.Fatalf("missing tokens err = %v", err)
	}
	for _, bad := range []string{"", "factory-recording-publisher", "projects/example-project/locations/us-central1/jobs/bad/../job"} {
		c := &CloudRunJobs{Tokens: tokens{value: "ya29.test"}}
		if _, err := c.RunJob(context.Background(), bad, nil); !errors.Is(err, ErrInvalidCloudRunJob) {
			t.Fatalf("bad job %q err = %v", bad, err)
		}
	}

	tokenErr := errors.New("metadata unreachable")
	if _, err := (&CloudRunJobs{Tokens: tokens{err: tokenErr}}).RunJob(context.Background(), validJob, nil); !errors.Is(err, tokenErr) {
		t.Fatalf("token err = %v", err)
	}

	srv, _ := serve(t, http.StatusForbidden, `{"error":{"message":"denied"}}`)
	c := &CloudRunJobs{Tokens: tokens{value: "ya29.test"}, Base: srv.URL, HTTP: srv.Client()}
	if _, err := c.RunJob(context.Background(), validJob, []string{"a"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("403 err = %v", err)
	}
}
