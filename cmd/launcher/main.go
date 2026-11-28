// Command launcher is the worker image's entry point (T027;
// specs/002-single-worker-batch-pilot/contracts/job.md, *Launcher*). It
// reads the launcher environment, fetches and verifies the job
// request, fetches credentials.json once, clones the signed source bundle,
// installs the hooks (FR-009), runs the fixture worker, the scripted critic
// or the OpenCode agent, and uploads manifest.json and launcher.log to the
// signed PUT URLs. It never prints a key or a signed URL.
//
// Exit codes: 0 the manifest was uploaded (its `outcome` says how the
// attempt ended); 70 a refusal before any work (bad environment, digest
// mismatch, `cache` present, expired credential URL); 1 an unexpected
// failure after work started (the manifest could not be uploaded).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/selamy-labs/software-factory-engine/internal/credentials"
	"github.com/selamy-labs/software-factory-engine/internal/runner"
)

func main() {
	if err := awaitLocalStart(credentials.Getenv(credentials.KeyFactoryLocalStart), os.Stdin); err != nil {
		os.Exit(ExitRefused)
	}
	policy, err := runner.ParseTargetPolicy(credentials.Getenv(credentials.KeyFactoryTargetPolicy))
	if err != nil {
		fmt.Fprintln(os.Stderr, "refuse: missing or invalid trusted target policy")
		os.Exit(ExitRefused)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	os.Exit(Run(ctx, realDeps(policy)))
}

// awaitLocalStart prevents local work before its process identity is durable.
func awaitLocalStart(mode string, input io.Reader) error {
	if mode == "" {
		return nil
	}
	if mode != "1" {
		return errors.New("invalid local start mode")
	}
	var token [1]byte
	if _, err := io.ReadFull(input, token[:]); err != nil || token[0] != 1 {
		return errors.New("local start was not authorized")
	}
	return nil
}

// realDeps wires the process: the environment, a bounded HTTP client, the
// attempt directory under $HOME (HOME=/home/nonroot on the image) and the
// two tool binaries from PATH.
func realDeps(policy runner.TargetRepoPolicy) Deps {
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return Deps{
		Getenv:          func(k credentials.Key) string { return credentials.Getenv(k) },
		Client:          objectClient(credentials.Getenv(credentials.KeyFactoryObjectSocket)),
		Workdir:         home + "/attempt",
		Bazelisk:        "bazelisk",
		OpenCode:        "opencode",
		CustomAllowlist: map[string]runner.TargetRepoPolicy{policy.Repository: policy},
		Stderr:          os.Stderr,
		Now:             time.Now,
	}
}
