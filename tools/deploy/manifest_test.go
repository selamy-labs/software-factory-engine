package deploy_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/selamy-labs/software-factory-engine/tools/deploy"
	"pgregory.net/rapid"
)

// readRunfile returns the bytes of a repository file declared in the
// go_test's `data`, from the Bazel runfiles tree or, outside Bazel, from the
// checkout relative to this package.
func readRunfile(t *testing.T, rel string) []byte {
	t.Helper()
	candidates := []string{rel, filepath.Join("..", "..", rel)}
	if dir := os.Getenv("TEST_SRCDIR"); dir != "" {
		candidates = append([]string{filepath.Join(dir, os.Getenv("TEST_WORKSPACE"), rel)}, candidates...)
	}
	for _, c := range candidates {
		if b, err := os.ReadFile(c); err == nil {
			return b
		}
	}
	t.Fatalf("%s not found in runfiles (tried %v)", rel, candidates)
	return nil
}

func manifestJSON(revision, infra, worker, controller, publisher, profile string, paused bool) []byte {
	return []byte(fmt.Sprintf(`{"revision":%q,"infra_revision":%q,"images":{"worker":%q,"controller":%q,"publisher":%q},"profile_digest":%q,"paused":%t}`,
		revision, infra, worker, controller, publisher, profile, paused))
}

// placeholderJSON is the unreleased placeholder as an explicit fixture, so
// these tests do not depend on what infra/deploy/release.json holds today.
func placeholderJSON() []byte {
	zero := deploy.ZeroDigest
	return manifestJSON(deploy.PlaceholderRevision, deploy.PlaceholderRevision, zero, zero, zero, zero, true)
}

// checkManifestLifecycle accepts the two states release.json may legitimately
// hold: the paused placeholder, with every revision and digest zero, or a
// release, with none of them zero and the digest of exactly these profile
// bytes. `paused` is free on a release: unpausing is a later manifest. Parsing
// has already proved the shapes, so anything else here is a mixed state.
func checkManifestLifecycle(m deploy.Manifest, profile []byte) error {
	revisions := []string{m.Revision, m.InfraRevision}
	digests := []string{m.Images.Worker, m.Images.Controller, m.Images.Publisher, m.ProfileDigest}
	zeros := 0
	for _, r := range revisions {
		if r == deploy.PlaceholderRevision {
			zeros++
		}
	}
	for _, d := range digests {
		if d == deploy.ZeroDigest {
			zeros++
		}
	}
	switch zeros {
	case len(revisions) + len(digests):
		if !m.Paused {
			return errors.New("the placeholder must be paused")
		}
		return nil
	case 0:
		return m.CheckProfile(profile)
	default:
		return fmt.Errorf("mixed manifest: %d of %d pins are placeholders", zeros, len(revisions)+len(digests))
	}
}

func TestCheckedInManifestIsInALegitimateLifecycleState(t *testing.T) {
	// Arrange
	data := readRunfile(t, "infra/deploy/release.json")
	profile := readRunfile(t, "infra/profiles/standard-v1.json")

	// Act
	m, err := deploy.ParseManifest(data)

	// Assert
	if err != nil {
		t.Fatalf("release.json must parse: %v", err)
	}
	if err := checkManifestLifecycle(m, profile); err != nil {
		t.Fatalf("release.json: %v", err)
	}
}

func TestManifestLifecycleAcceptsBothLegitimateStates(t *testing.T) {
	// Arrange
	profile := []byte("profile bytes")
	real := strings.Repeat("ab", 20)
	image := "sha256:" + strings.Repeat("cd", 32)
	cases := map[string][]byte{
		"placeholder":      placeholderJSON(),
		"paused release":   manifestJSON(real, real, image, image, image, deploy.Digest(profile), true),
		"unpaused release": manifestJSON(real, real, image, image, image, deploy.Digest(profile), false),
	}

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			m, err := deploy.ParseManifest(data)
			if err != nil {
				t.Fatalf("fixture must parse: %v", err)
			}
			err = checkManifestLifecycle(m, profile)

			// Assert
			if err != nil {
				t.Fatalf("want accepted, got %v", err)
			}
		})
	}
}

func TestManifestLifecycleRefusesEveryMixedOrInvalidState(t *testing.T) {
	// Arrange
	profile := []byte("profile bytes")
	real := strings.Repeat("ab", 20)
	image := "sha256:" + strings.Repeat("cd", 32)
	pin := deploy.Digest(profile)
	zeroRev, zero := deploy.PlaceholderRevision, deploy.ZeroDigest
	cases := map[string]struct {
		data []byte
		want string
	}{
		"unpaused placeholder":        {manifestJSON(zeroRev, zeroRev, zero, zero, zero, zero, false), "must be paused"},
		"release with zero revision":  {manifestJSON(zeroRev, real, image, image, image, pin, true), "mixed manifest: 1 of 6"},
		"release with zero infra":     {manifestJSON(real, zeroRev, image, image, image, pin, true), "mixed manifest: 1 of 6"},
		"release with zero worker":    {manifestJSON(real, real, zero, image, image, pin, true), "mixed manifest: 1 of 6"},
		"release with zero control":   {manifestJSON(real, real, image, zero, image, pin, true), "mixed manifest: 1 of 6"},
		"release with zero publisher": {manifestJSON(real, real, image, image, zero, pin, true), "mixed manifest: 1 of 6"},
		"release with zero profile":   {manifestJSON(real, real, image, image, image, zero, true), "mixed manifest: 1 of 6"},
		"placeholder with revision":   {manifestJSON(real, zeroRev, zero, zero, zero, zero, true), "mixed manifest: 5 of 6"},
		"placeholder with infra":      {manifestJSON(zeroRev, real, zero, zero, zero, zero, true), "mixed manifest: 5 of 6"},
		"placeholder with worker":     {manifestJSON(zeroRev, zeroRev, image, zero, zero, zero, true), "mixed manifest: 5 of 6"},
		"placeholder with control":    {manifestJSON(zeroRev, zeroRev, zero, image, zero, zero, true), "mixed manifest: 5 of 6"},
		"placeholder with publisher":  {manifestJSON(zeroRev, zeroRev, zero, zero, image, zero, true), "mixed manifest: 5 of 6"},
		"placeholder with profile":    {manifestJSON(zeroRev, zeroRev, zero, zero, zero, pin, true), "mixed manifest: 5 of 6"},
		"release of another profile":  {manifestJSON(real, real, image, image, image, deploy.Digest([]byte("other")), true), "does not match the profile bytes"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			// Act
			m, err := deploy.ParseManifest(c.data)
			if err != nil {
				t.Fatalf("fixture must parse: %v", err)
			}
			err = checkManifestLifecycle(m, profile)

			// Assert
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestCheckedInProfileHasTheExampleValues(t *testing.T) {
	// Arrange
	data := readRunfile(t, "infra/profiles/standard-v1.json")
	want := deploy.Profile{
		Name:          "standard-v1",
		MachineType:   "e2-standard-4",
		BootDiskGB:    50,
		QueueBound:    "1800s",
		RunBound:      "3600s",
		MaxRetryCount: 0,
		Region:        "us-central1",
		Network:       "example-factory-workers",
		Subnet:        "example-factory-workers-us-central1",
	}

	// Act
	got, err := deploy.ParseProfile(data)

	// Assert
	if err != nil || got != want {
		t.Fatalf("want example profile %+v, got %+v (err %v)", want, got, err)
	}
}

func TestProfileDigestHasTheContractForm(t *testing.T) {
	// Arrange
	data := readRunfile(t, "infra/profiles/standard-v1.json")
	form := regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

	// Act
	digest := deploy.Digest(data)

	// Assert
	if !form.MatchString(digest) || digest == deploy.ZeroDigest {
		t.Fatalf("profile digest %q is not a real sha256: digest", digest)
	}
}

func TestReleasedManifestMustPinTheProfileBytes(t *testing.T) {
	// Arrange
	profile := readRunfile(t, "infra/profiles/standard-v1.json")
	real := strings.Repeat("ab", 20)
	image := "sha256:" + strings.Repeat("cd", 32)
	pinned, _ := deploy.ParseManifest(manifestJSON(real, real, image, image, image, deploy.Digest(profile), false))
	placeholder, _ := deploy.ParseManifest(placeholderJSON())

	// Act
	pinnedErr := pinned.CheckProfile(profile)
	placeholderErr := placeholder.CheckProfile(profile)

	// Assert
	if pinnedErr != nil || placeholderErr == nil {
		t.Fatalf("want the pinned manifest accepted and the placeholder refused, got %v / %v", pinnedErr, placeholderErr)
	}
	if pinned.Unreleased() || !placeholder.Unreleased() {
		t.Fatalf("want only the placeholder unreleased, got %t / %t", pinned.Unreleased(), placeholder.Unreleased())
	}
}

func TestParseManifestRejectsEveryMalformedShape(t *testing.T) {
	// Arrange
	ok := strings.Repeat("0", 40)
	zero := deploy.ZeroDigest
	cases := map[string][]byte{
		"malformed json":      []byte("{"),
		"unknown field":       []byte(`{"revision":"` + ok + `","infra_revision":"` + ok + `","images":{"worker":"` + zero + `","controller":"` + zero + `","publisher":"` + zero + `"},"profile_digest":"` + zero + `","paused":true,"tag":"latest"}`),
		"missing paused":      []byte(`{"revision":"` + ok + `","infra_revision":"` + ok + `","images":{"worker":"` + zero + `","controller":"` + zero + `","publisher":"` + zero + `"},"profile_digest":"` + zero + `"}`),
		"short revision":      manifestJSON(ok[:39], ok, zero, zero, zero, zero, true),
		"short infra":         manifestJSON(ok, ok[:39], zero, zero, zero, zero, true),
		"tag not digest":      manifestJSON(ok, ok, "latest", zero, zero, zero, true),
		"upper-case digest":   manifestJSON(ok, ok, zero, strings.ToUpper(zero), zero, zero, true),
		"missing publisher":   manifestJSON(ok, ok, zero, zero, "", zero, true),
		"sha1 profile digest": manifestJSON(ok, ok, zero, zero, zero, "sha1:"+ok, true),
	}

	for name, data := range cases {
		// Act
		_, err := deploy.ParseManifest(data)

		// Assert
		if err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}

func TestParseProfileRejectsEveryMalformedShape(t *testing.T) {
	// Arrange
	good := `"name":"standard-v1","machine_type":"e2-standard-4","boot_disk_gb":50,"queue_bound":"1800s","run_bound":"3600s","max_retry_count":0,"region":"us-central1","network":"example-factory-workers","subnet":"example-factory-workers-us-central1"`
	cases := map[string]string{
		"malformed json":  "{",
		"unknown field":   `{` + good + `,"image":"sha256:00"}`,
		"retry not zero":  `{` + strings.Replace(good, `"max_retry_count":0`, `"max_retry_count":1`, 1) + `}`,
		"zero disk":       `{` + strings.Replace(good, `"boot_disk_gb":50`, `"boot_disk_gb":0`, 1) + `}`,
		"minutes bound":   `{` + strings.Replace(good, `"queue_bound":"1800s"`, `"queue_bound":"30m"`, 1) + `}`,
		"missing network": `{` + strings.Replace(good, `"network":"example-factory-workers"`, `"network":""`, 1) + `}`,
		"bad region":      `{` + strings.Replace(good, `"region":"us-central1"`, `"region":"US"`, 1) + `}`,
	}

	for name, data := range cases {
		// Act
		_, err := deploy.ParseProfile([]byte(data))

		// Assert
		if err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}

// reviewedReleaseStep and reviewedPlanStep are the exact live text of the two
// upload steps. Both upload write-once through the JSON API with the token on
// stdin: the image builder holds only storage.objects.create on releases/, and
// the deploy identity's plans/ condition cannot grant object listing, so
// `gcloud storage cp --no-clobber` fails for each. binding.json goes last, so a
// partial plan upload is never applicable. Changing either step means changing
// this text in review, after running the upload's refusal checks again.
const reviewedReleaseStep = `name: gcr.io/cloud-builders/gcloud@sha256:337f4838ceb7e7f9c2b914e2b51b73db9e0f2ed98d9c899fe2596e94e7ffb99c
env:
- PROJECT_ID=$PROJECT_ID
- COMMIT_SHA=$COMMIT_SHA
- REGION=$_REGION
- REGISTRY=$_REGISTRY
- ARTIFACTS_BUCKET=$_ARTIFACTS_BUCKET
script: |
#!/usr/bin/env bash
set -euo pipefail
repo="${REGION}-docker.pkg.dev/${PROJECT_ID}/${REGISTRY}"
digest() {
local d
d="$(gcloud artifacts docker images describe "${repo}/$1:${COMMIT_SHA}" --format='value(image_summary.digest)')"
[[ "$d" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "refuse: no digest for $1" >&2; exit 1; }
[[ "$d" == "$(cat "/workspace/.cache/factory-build/$1.digest")" ]] || { echo "refuse: $1 is not the digest Bazel built" >&2; exit 1; }
printf '%s' "$d"
}
worker="$(digest worker)"
controller="$(digest controller)"
publisher="$(digest publisher)"
profile="sha256:$(sha256sum /workspace/infra/profiles/standard-v1.json | cut -d' ' -f1)"
out="/workspace/.cache/factory-build/${COMMIT_SHA}.json"
printf '{\n  "revision": "%s",\n  "images": {\n    "worker": "%s",\n    "controller": "%s",\n    "publisher": "%s"\n  },\n  "profile_digest": "%s"\n}\n' \
"$COMMIT_SHA" "$worker" "$controller" "$publisher" "$profile" >"$out"
cat "$out"
token="$(gcloud auth print-access-token)"
[[ -n "$token" ]] || { echo "refuse: no access token" >&2; exit 1; }
printf 'header = "Authorization: Bearer %s"\n' "$token" | curl --config - \
-fsS --connect-timeout 10 --max-time 30 --retry 3 --retry-max-time 90 \
-X POST --data-binary "@$out" -H "Content-Type: application/json" \
"https://storage.googleapis.com/upload/storage/v1/b/${ARTIFACTS_BUCKET}/o?uploadType=media&name=releases%2F${COMMIT_SHA}.json&ifGenerationMatch=0"`

const reviewedPlanStep = `name: gcr.io/cloud-builders/gcloud@sha256:337f4838ceb7e7f9c2b914e2b51b73db9e0f2ed98d9c899fe2596e94e7ffb99c
env:
- COMMIT_SHA=$COMMIT_SHA
- ARTIFACTS_BUCKET=$_ARTIFACTS_BUCKET
- STATE_BUCKET=$_STATE_BUCKET
- STATE_PREFIX=$_STATE_PREFIX
- INFRA_ROOT=$_INFRA_ROOT
- TF_IN_AUTOMATION=1
- TF_INPUT=0
script: |
#!/usr/bin/env bash
set -euo pipefail
export PATH="/workspace/.cache/factory-deploy/bin:$PATH"
out="/workspace/.cache/factory-deploy/plan"
mkdir -p "$out"
cd "/workspace/.cache/factory-deploy/infrastructure/${INFRA_ROOT}"
tofu init -input=false -lockfile=readonly \
-backend-config="bucket=${STATE_BUCKET}" -backend-config="prefix=${STATE_PREFIX}"
jq '{release: .}' /workspace/infra/deploy/release.json >"$out/release.tfvars.json"
tofu plan -input=false -lock-timeout=5m -out="$out/tfplan" \
-var-file="$out/release.tfvars.json"
tofu show -json "$out/tfplan" >"$out/plan.json"
/workspace/infra/deploy/scripts/delete_guard.sh "$out/plan.json"
/workspace/infra/deploy/scripts/binding.sh "$COMMIT_SHA" "$out/tfplan" \
/workspace/infra/deploy/release.json /workspace/infra/profiles/standard-v1.json "$out/binding.json"
cat "$out/binding.json"
token="$(gcloud auth print-access-token)"
[[ -n "$token" ]] || { echo "refuse: no access token" >&2; exit 1; }
for file in tfplan plan.json binding.json; do
printf 'header = "Authorization: Bearer %s"\n' "$token" | curl --config - \
-fsS --connect-timeout 10 --max-time 60 --retry 3 --retry-max-time 180 \
-X POST --data-binary "@$out/$file" -H "Content-Type: application/octet-stream" \
"https://storage.googleapis.com/upload/storage/v1/b/${ARTIFACTS_BUCKET}/o?uploadType=media&name=plans%2F${COMMIT_SHA}%2F${file}&ifGenerationMatch=0"
done`

// liveLines returns the trimmed lines of text that are neither blank nor
// comments, keeping the shebang, which changes how a script runs.
func liveLines(text string) []string {
	var live []string
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line != "" && (!strings.HasPrefix(line, "#") || strings.HasPrefix(line, "#!")) {
			live = append(live, line)
		}
	}
	return live
}

// uploadStepProblem returns the first way a pipeline departs from its reviewed
// upload step, or "". The step must be the pipeline's last, and no step may run
// the storage CLI. This is a regression tripwire, not proof of the properties
// themselves; those come from running the upload.
func uploadStepProblem(pipeline, id, reviewed string) string {
	for _, line := range liveLines(pipeline) {
		if strings.Contains(line, "gsutil") || regexp.MustCompile(`gcloud\b.*\bstorage\b`).MatchString(line) {
			return "storage CLI needs access this identity lacks: " + line
		}
	}
	header, _, _ := strings.Cut(pipeline, "\nsteps:\n")
	if slices.Contains(liveLines(header), "env:") {
		return "options set a build-wide env"
	}
	_, step, found := strings.Cut(pipeline, "- id: "+id+"\n")
	if !found {
		return "no " + id + " step"
	}
	if strings.Join(liveLines(step), "\n") != reviewed {
		return id + " step differs from its reviewed text"
	}
	return ""
}

// reviewedBuildSteps is the live text of every step of cloudbuild-build.yaml.example.
// Nothing structural is inferred: a step added, a builder changed, a line
// reordered, a failure allowed or an image built outside Bazel all differ from
// this text. Changing the pipeline means changing this text in review.
const reviewedBuildSteps = `- id: images
name: mirror.gcr.io/library/python@sha256:a5bab0ff300f91231c2e68bf73a8a8d60762ac39ce1c50eaf6803e4c38a9062b
script: |
#!/usr/bin/env bash
set -euo pipefail
bazelisk_sha256="5a408715e932c0250d28bd84555f12edbf70117de42f9181691c736eacc4a992"
out=/workspace/.cache/factory-build
mkdir -p "$out/bin"
curl -fsSL --retry 3 -o "$out/bin/bazelisk" \
"https://github.com/bazelbuild/bazelisk/releases/download/v1.29.0/bazelisk-linux-amd64"
echo "$bazelisk_sha256  $out/bin/bazelisk" | sha256sum -c --quiet
chmod 0755 "$out/bin/bazelisk"
cd /workspace
export DOCKER_CONFIG="$out/no-docker-credentials"
bazel=("$out/bin/bazelisk" --output_user_root=/workspace/.cache/bazel --bazelrc=/workspace/infra/deploy/cloudbuild.bazelrc)
"${bazel[@]}" test //infra/image:image_test
"${bazel[@]}" build //infra/image:digests //infra/image:worker_tarball
bin="$("${bazel[@]}" info bazel-bin)"
for name in worker controller publisher; do
cp "$bin/infra/image/${name}_image.json.sha256" "$out/$name.digest"
"${bazel[@]}" run --script_path="$out/push_$name" "//infra/image:push_$name"
done
cp "$bin/infra/image/worker_load/tarball.tar" "$out/worker.tar"
- id: smoke
name: gcr.io/cloud-builders/docker@sha256:0aca0f95e1ba8f9107263d3e9782d5ce99a5b60d35b3f8985e4534b65552636f
script: |
#!/usr/bin/env bash
set -euo pipefail
docker load -i /workspace/.cache/factory-build/worker.tar
docker run --rm --network=none --entrypoint /bin/bash factory-worker:smoke \
-c "$(cat /workspace/infra/image/worker/smoke.sh)" worker-smoke
- id: push
name: gcr.io/cloud-builders/gcloud@sha256:337f4838ceb7e7f9c2b914e2b51b73db9e0f2ed98d9c899fe2596e94e7ffb99c
env:
- PROJECT_ID=$PROJECT_ID
- COMMIT_SHA=$COMMIT_SHA
- REGION=$_REGION
- REGISTRY=$_REGISTRY
script: |
#!/usr/bin/env bash
set -euo pipefail
repo="${REGION}-docker.pkg.dev/${PROJECT_ID}/${REGISTRY}"
gcloud auth configure-docker "${REGION}-docker.pkg.dev" --quiet
for name in worker controller publisher; do
"/workspace/.cache/factory-build/push_$name" --repository "${repo}/${name}" --tag "${COMMIT_SHA}"
done
- id: release
name: gcr.io/cloud-builders/gcloud@sha256:337f4838ceb7e7f9c2b914e2b51b73db9e0f2ed98d9c899fe2596e94e7ffb99c
env:
- PROJECT_ID=$PROJECT_ID
- COMMIT_SHA=$COMMIT_SHA
- REGION=$_REGION
- REGISTRY=$_REGISTRY
- ARTIFACTS_BUCKET=$_ARTIFACTS_BUCKET
script: |
#!/usr/bin/env bash
set -euo pipefail
repo="${REGION}-docker.pkg.dev/${PROJECT_ID}/${REGISTRY}"
digest() {
local d
d="$(gcloud artifacts docker images describe "${repo}/$1:${COMMIT_SHA}" --format='value(image_summary.digest)')"
[[ "$d" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "refuse: no digest for $1" >&2; exit 1; }
[[ "$d" == "$(cat "/workspace/.cache/factory-build/$1.digest")" ]] || { echo "refuse: $1 is not the digest Bazel built" >&2; exit 1; }
printf '%s' "$d"
}
worker="$(digest worker)"
controller="$(digest controller)"
publisher="$(digest publisher)"
profile="sha256:$(sha256sum /workspace/infra/profiles/standard-v1.json | cut -d' ' -f1)"
out="/workspace/.cache/factory-build/${COMMIT_SHA}.json"
printf '{\n  "revision": "%s",\n  "images": {\n    "worker": "%s",\n    "controller": "%s",\n    "publisher": "%s"\n  },\n  "profile_digest": "%s"\n}\n' \
"$COMMIT_SHA" "$worker" "$controller" "$publisher" "$profile" >"$out"
cat "$out"
token="$(gcloud auth print-access-token)"
[[ -n "$token" ]] || { echo "refuse: no access token" >&2; exit 1; }
printf 'header = "Authorization: Bearer %s"\n' "$token" | curl --config - \
-fsS --connect-timeout 10 --max-time 30 --retry 3 --retry-max-time 90 \
-X POST --data-binary "@$out" -H "Content-Type: application/json" \
"https://storage.googleapis.com/upload/storage/v1/b/${ARTIFACTS_BUCKET}/o?uploadType=media&name=releases%2F${COMMIT_SHA}.json&ifGenerationMatch=0"`

// buildPipelineProblem returns the first way cloudbuild-build.yaml.example departs from
// its reviewed text, or "". GitHub CI never runs the pipeline file.
func buildPipelineProblem(pipeline string) string {
	if got := uploadStepProblem(pipeline, "release", reviewedReleaseStep); got != "" {
		return got
	}
	_, steps, found := strings.Cut(pipeline, "\nsteps:\n")
	if !found {
		return "no steps"
	}
	if strings.Join(liveLines(steps), "\n") != reviewedBuildSteps {
		return "the steps text differs from its reviewed text"
	}
	return ""
}

func TestBuildPipelinePolicy(t *testing.T) {
	// Arrange: the shipped pipeline, and regressions of it. Every change to a
	// step differs; the list records the ones a reviewer tried.
	shipped := string(readRunfile(t, "infra/deploy/cloudbuild-build.yaml.example"))
	stdin := `printf 'header = "Authorization: Bearer %s"\n' "$token" | curl --config - \`
	destination := `"https://storage.googleapis.com/upload/storage/v1/b/${ARTIFACTS_BUCKET}/o?uploadType=media&name=releases%2F${COMMIT_SHA}.json&ifGenerationMatch=0"`
	insert := func(line string) [2]string {
		return [2]string{"      cat \"$out\"\n", "      " + line + "\n      cat \"$out\"\n"}
	}
	load := "      docker load -i /workspace/.cache/factory-build/worker.tar\n"
	cases := []struct {
		name     string
		from, to string
		want     string
	}{
		{"original no-clobber upload", destination, `gcloud storage cp --no-clobber "$out" "gs://${ARTIFACTS_BUCKET}/releases/${COMMIT_SHA}.json"`, "storage CLI"},
		{"storage read in another step", load, "      gcloud beta storage ls gs://x\n" + load, "storage CLI"},
		{"token in argv", stdin, `curl -H "Authorization: Bearer ${token}" \`, "differs"},
		{"curl tracing", "-fsS --connect-timeout", "-v -fsS --connect-timeout", "differs"},
		{"--no-fail added", "--retry-max-time 90", "--retry-max-time 90 --no-fail", "differs"},
		{"no time bound", " --max-time 30", " --max-time 0", "differs"},
		{"overwrite allowed", "&ifGenerationMatch=0", "", "differs"},
		{"upload commented out", "      " + destination, "      # " + destination, "differs"},
		{"upload skipped", insert("exit")[0], insert("exit")[1], "differs"},
		{"trap prints state", insert("trap 'declare -p' EXIT")[0], insert("trap 'declare -p' EXIT")[1], "differs"},
		{"printf builtin disabled", insert("enable -n printf")[0], insert("enable -n printf")[1], "differs"},
		{"curl replaced by PATH", insert(`PATH="/tmp/shim:$PATH"`)[0], insert(`PATH="/tmp/shim:$PATH"`)[1], "differs"},
		{"bucket redirected", insert("ARTIFACTS_BUCKET=other")[0], insert("ARTIFACTS_BUCKET=other")[1], "differs"},
		{"exit code allowed", "  - id: release\n", "  - id: release\n    allowExitCodes: [22]\n", "differs"},
		{"failure allowed", "  - id: release\n", "  - id: release\n    allowFailure: true\n", "differs"},
		{"build-wide xtrace", "options:\n", "options:\n  env:\n    - SHELLOPTS=xtrace\n", "build-wide"},
		{"registry digest not compared", `        [[ "$d" == "$(cat "/workspace/.cache/factory-build/$1.digest")" ]] || { echo "refuse: $1 is not the digest Bazel built" >&2; exit 1; }` + "\n", "", "differs"},
		{"Dockerfile build back", load, "      docker build -f Dockerfile .\n", "differs"},
		{"a standard build step", "  - id: smoke\n", "  - id: evil\n    name: gcr.io/cloud-builders/docker\n    args: ['build', '-t', 'factory-worker:smoke', '.']\n  - id: smoke\n", "differs"},
		{"build split over lines", load, "      docker \\\n        build .\n" + load, "differs"},
		{"buildx", load, "      docker-buildx build .\n" + load, "differs"},
		{"gcloud builds submit", load, "      gcloud builds submit --tag x\n" + load, "differs"},
		{"indirect docker", load, "      d=docker; \"$d\" build .\n" + load, "differs"},
		{"crane append", load, "      crane append\n" + load, "differs"},
		{"host go build", "      cd /workspace\n", "      cd /workspace\n      go  build ./cmd/controller\n", "differs"},
		{"apt in a step", "      cd /workspace\n", "      cd /workspace\n      apt-get install -y gcc\n", "differs"},
		{"another tarball loaded", load, load + "      docker load -i /tmp/other.tar\n", "differs"},
		{"smoke exits early", load, "      exit 0\n" + load, "differs"},
		{"smoke trap", load, "      trap 'exit 0' EXIT\n" + load, "differs"},
		{"smoke builder unpinned", "  - id: smoke\n    name: gcr.io/cloud-builders/docker@sha256:0aca0f95e1ba8f9107263d3e9782d5ce99a5b60d35b3f8985e4534b65552636f\n", "  - id: smoke\n    name: gcr.io/cloud-builders/docker\n", "differs"},
		{"image test skipped", `      "${bazel[@]}" test //infra/image:image_test` + "\n", "", "differs"},
		{"smoke before the image exists", "  - id: smoke\n", "  - id: push\n", "differs"},
		{"smoke script not run", `-c "$(cat /workspace/infra/image/worker/smoke.sh)" worker-smoke`, "true", "differs"},
		{"smoke with network", "docker run --rm --network=none --entrypoint", "docker run --rm --entrypoint", "differs"},
		{"smoke failure allowed", "  - id: smoke\n", "  - id: smoke\n    allowFailure: true\n", "differs"},
		{"smoke failure allowed, snake case", "  - id: smoke\n", "  - id: smoke\n    allow_failure: true\n", "differs"},
		{"smoke exit code allowed", "  - id: smoke\n", "  - id: smoke\n    allowExitCodes: [1]\n", "differs"},
		{"build failure allowed", "  - id: images\n", "  - id: images\n    allowFailure: true\n", "differs"},
		{"push not waiting", "  - id: push\n", "  - id: push\n    waitFor: ['-']\n", "differs"},
		{"push not waiting, snake case", "  - id: push\n", "  - id: push\n    wait_for: ['-']\n", "differs"},
		{"push untagged", ` --tag "${COMMIT_SHA}"`, "", "differs"},
		{"anonymous pull disabled", `      export DOCKER_CONFIG="$out/no-docker-credentials"` + "\n", "", "differs"},
		{"repo contents cache back inside the workspace", ` --bazelrc=/workspace/infra/deploy/cloudbuild.bazelrc)`, ")", "differs"},
		{"output root outside the workspace", `--output_user_root=/workspace/.cache/bazel`, `--output_user_root=/tmp/bazel`, "differs"},
	}

	// Act / Assert
	if got := buildPipelineProblem(shipped); got != "" {
		t.Fatalf("shipped pipeline refused: %s", got)
	}
	for _, c := range cases {
		mutant := strings.Replace(shipped, c.from, c.to, 1)
		if mutant == shipped {
			t.Fatalf("%s: fixture text not found in the shipped pipeline", c.name)
		}
		if got := buildPipelineProblem(mutant); !strings.Contains(got, c.want) {
			t.Fatalf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// A comment or blank line is not a change.
	commented := strings.Replace(shipped, "  - id: smoke\n", "  # a note\n\n  - id: smoke\n", 1)
	if got := buildPipelineProblem(commented); got != "" {
		t.Fatalf("comment refused: %s", got)
	}
}

func TestCloudBuildBazelrcDisablesOnlyTheRepoContentsCache(t *testing.T) {
	// Arrange: the one rc file the images step adds to the repository's own.
	live := liveLines(string(readRunfile(t, "infra/deploy/cloudbuild.bazelrc")))

	// Act / Assert: exactly one directive, the cache disabled, nothing else
	// (a second line could weaken a gate from .bazelrc, such as the lockfile).
	if len(live) != 1 || live[0] != "common --repo_contents_cache=" {
		t.Fatalf("cloudbuild.bazelrc live lines: %q", live)
	}
}

func TestPlanUploadPolicy(t *testing.T) {
	// Arrange: the shipped plan pipeline, and regressions of it.
	shipped := string(readRunfile(t, "infra/deploy/cloudbuild-plan.yaml.example"))
	cases := []struct{ name, from, to, want string }{
		{"original no-clobber upload", `"https://storage.googleapis.com/upload/storage/v1/b/${ARTIFACTS_BUCKET}/o?uploadType=media&name=plans%2F${COMMIT_SHA}%2F${file}&ifGenerationMatch=0"`, `gcloud storage cp --no-clobber "$out/$file" "gs://${ARTIFACTS_BUCKET}/plans/${COMMIT_SHA}/"`, "storage CLI"},
		{"binding not last", `for file in tfplan plan.json binding.json; do`, `for file in binding.json tfplan plan.json; do`, "differs"},
		{"a saved file left out", `for file in tfplan plan.json binding.json; do`, `for file in tfplan binding.json; do`, "differs"},
		{"overwrite allowed", "&ifGenerationMatch=0", "", "differs"},
		{"no time bound", " --max-time 60", " --max-time 0", "differs"},
		{"xtrace", "      cat \"$out/binding.json\"\n", "      set -x\n      cat \"$out/binding.json\"\n", "differs"},
		{"delete guard removed", "      /workspace/infra/deploy/scripts/delete_guard.sh \"$out/plan.json\"\n", "", "differs"},
	}

	// Act / Assert
	if got := uploadStepProblem(shipped, "plan", reviewedPlanStep); got != "" {
		t.Fatalf("shipped pipeline refused: %s", got)
	}
	for _, c := range cases {
		mutant := strings.Replace(shipped, c.from, c.to, 1)
		if mutant == shipped {
			t.Fatalf("%s: fixture text not found in the shipped pipeline", c.name)
		}
		if got := uploadStepProblem(mutant, "plan", reviewedPlanStep); !strings.Contains(got, c.want) {
			t.Fatalf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestWorkerSmokeStartsItsHostTools(t *testing.T) {
	// Arrange: Go binaries need a host compiler for C toolchain detection, and
	// py_binary and py_test need python3 to start, in the fixture target.
	// This holds the text of the smoke; only Cloud Build runs it.
	live := liveLines(string(readRunfile(t, "infra/image/worker/smoke.sh")))

	// Act / Assert
	for _, want := range []string{
		`[ "$(timeout 30 opencode --version)" = 1.18.30 ]`,
		`[ "$(id -u):$(id -g)" = "65532:65532" ]`,
		`gcc -x c -o c-smoke smoke.c`,
		`g++ -x c++ -o cxx-smoke smoke.cc`,
		`./cxx-smoke`,
		`timeout 30 /usr/local/bin/entrypoint >launcher.out 2>&1 || status=$?`,
	} {
		if !slices.Contains(live, want) {
			t.Fatalf("worker smoke lacks %s", want)
		}
	}
}

// Any manifest whose revisions and digests have the contract's form parses,
// and every field round-trips unchanged.
func TestPropertyValidManifestRoundTrips(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		rev := rapid.StringMatching(`^[0-9a-f]{40}$`)
		dig := rapid.StringMatching(`^sha256:[0-9a-f]{64}$`)
		want := deploy.Manifest{
			Revision:      rev.Draw(rt, "revision"),
			InfraRevision: rev.Draw(rt, "infra_revision"),
			Images:        deploy.Images{Worker: dig.Draw(rt, "worker"), Controller: dig.Draw(rt, "controller"), Publisher: dig.Draw(rt, "publisher")},
			ProfileDigest: dig.Draw(rt, "profile_digest"),
			Paused:        rapid.Bool().Draw(rt, "paused"),
		}

		// Act
		got, err := deploy.ParseManifest(manifestJSON(want.Revision, want.InfraRevision, want.Images.Worker, want.Images.Controller, want.Images.Publisher, want.ProfileDigest, want.Paused))

		// Assert
		if err != nil || got != want {
			rt.Fatalf("want %+v, got %+v (err %v)", want, got, err)
		}
	})
}

// A digest with any single character outside [0-9a-f] is never accepted,
// wherever it appears.
func TestPropertyCorruptedDigestIsRejected(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Arrange
		ok := strings.Repeat("0", 40)
		good := "sha256:" + rapid.StringMatching(`^[0-9a-f]{64}$`).Draw(rt, "hex")
		pos := rapid.IntRange(7, len(good)-1).Draw(rt, "pos")
		bad := good[:pos] + rapid.StringMatching(`^[g-zG-Z]$`).Draw(rt, "char") + good[pos+1:]
		slot := rapid.IntRange(0, 3).Draw(rt, "slot")
		digests := []string{good, good, good, good}
		digests[slot] = bad

		// Act
		_, err := deploy.ParseManifest(manifestJSON(ok, ok, digests[0], digests[1], digests[2], digests[3], true))

		// Assert
		if err == nil {
			rt.Fatalf("corrupted digest %q in slot %d was accepted", bad, slot)
		}
	})
}
