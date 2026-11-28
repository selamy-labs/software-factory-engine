// Package deploy parses and validates the versioned deployment
// configuration: the release manifest (infra/deploy/release.json, schema in
// contracts/infrastructure.md *Release manifest*) and the job profile
// (infra/profiles/standard-v1.json, contracts/job.md *Profile*).
//
// Consumers: the T016 test (`//tools/deploy:deploy_test`) proves that the
// checked-in files have the contract's shape; the controller's
// `--print-release` dry pass (T018, P04) reads the same types.
package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// PlaceholderRevision is the revision of the checked-in, unreleased
// manifest: forty zeros, syntactically a SHA, obviously not a commit.
const PlaceholderRevision = "0000000000000000000000000000000000000000"

// ZeroDigest is the digest every image and the profile carry in the
// placeholder manifest.
const ZeroDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

var (
	revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	durationPattern = regexp.MustCompile(`^[1-9][0-9]*s$`)
)

// Images are the three image digests a release pins.
type Images struct {
	Worker     string `json:"worker"`
	Controller string `json:"controller"`
	Publisher  string `json:"publisher"`
}

// Manifest is infra/deploy/release.json.
type Manifest struct {
	Revision      string `json:"revision"`
	InfraRevision string `json:"infra_revision"`
	Images        Images `json:"images"`
	ProfileDigest string `json:"profile_digest"`
	Paused        bool   `json:"paused"`
}

// rawManifest detects a missing `paused`: a manifest that does not say
// whether the schedulers run is not a manifest.
type rawManifest struct {
	Revision      string `json:"revision"`
	InfraRevision string `json:"infra_revision"`
	Images        Images `json:"images"`
	ProfileDigest string `json:"profile_digest"`
	Paused        *bool  `json:"paused"`
}

// ParseManifest decodes and validates a release manifest. Unknown fields,
// a missing `paused`, and any revision or digest outside the contract's
// patterns are errors.
func ParseManifest(data []byte) (Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var raw rawManifest
	if err := dec.Decode(&raw); err != nil {
		return Manifest{}, fmt.Errorf("release manifest: %w", err)
	}
	if raw.Paused == nil {
		return Manifest{}, errors.New("release manifest: paused is required")
	}
	m := Manifest{
		Revision:      raw.Revision,
		InfraRevision: raw.InfraRevision,
		Images:        raw.Images,
		ProfileDigest: raw.ProfileDigest,
		Paused:        *raw.Paused,
	}
	return m, m.validate()
}

type patternCheck struct {
	field   string
	value   string
	pattern *regexp.Regexp
}

func (m Manifest) validate() error {
	checks := []patternCheck{
		{"revision", m.Revision, revisionPattern},
		{"infra_revision", m.InfraRevision, revisionPattern},
		{"images.worker", m.Images.Worker, digestPattern},
		{"images.controller", m.Images.Controller, digestPattern},
		{"images.publisher", m.Images.Publisher, digestPattern},
		{"profile_digest", m.ProfileDigest, digestPattern},
	}
	return firstPatternFailure("release manifest", checks)
}

func firstPatternFailure(what string, checks []patternCheck) error {
	for _, c := range checks {
		if !c.pattern.MatchString(c.value) {
			return fmt.Errorf("%s: %s %q does not match %s", what, c.field, c.value, c.pattern)
		}
	}
	return nil
}

// Unreleased reports whether the manifest is the checked-in placeholder.
// A placeholder is never applied; the pipeline only ever sees it paused.
func (m Manifest) Unreleased() bool {
	return m.Revision == PlaceholderRevision
}

// CheckProfile reports whether the manifest pins exactly these profile
// bytes. The plan build makes the same check before writing the binding.
func (m Manifest) CheckProfile(profile []byte) error {
	if got := Digest(profile); got != m.ProfileDigest {
		return fmt.Errorf("release manifest: profile_digest %s does not match the profile bytes (%s)", m.ProfileDigest, got)
	}
	return nil
}

// Digest is the contract's digest form of some bytes: "sha256:" followed
// by lower-case hex SHA-256.
func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Profile is infra/profiles/standard-v1.json. Durations are the JSON form
// of google.protobuf.Duration restricted to whole seconds, "<n>s".
type Profile struct {
	Name          string `json:"name"`
	MachineType   string `json:"machine_type"`
	BootDiskGB    int    `json:"boot_disk_gb"`
	QueueBound    string `json:"queue_bound"`
	RunBound      string `json:"run_bound"`
	MaxRetryCount int    `json:"max_retry_count"`
	Region        string `json:"region"`
	Network       string `json:"network"`
	Subnet        string `json:"subnet"`
}

// ParseProfile decodes and validates a job profile. Unknown fields, an
// empty name or placement, a non-positive disk, a bound that is not whole
// seconds, and any retry count other than zero (the controller is the only
// retry owner, contracts/job.md *Retries*) are errors.
func ParseProfile(data []byte) (Profile, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return Profile{}, fmt.Errorf("job profile: %w", err)
	}
	return p, p.validate()
}

func (p Profile) validate() error {
	required := []patternCheck{
		{"name", p.Name, regexp.MustCompile(`^[a-z0-9-]+$`)},
		{"machine_type", p.MachineType, regexp.MustCompile(`^[a-z0-9-]+$`)},
		{"queue_bound", p.QueueBound, durationPattern},
		{"run_bound", p.RunBound, durationPattern},
		{"region", p.Region, regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]$`)},
		{"network", p.Network, regexp.MustCompile(`^[a-z][a-z0-9-]*$`)},
		{"subnet", p.Subnet, regexp.MustCompile(`^[a-z][a-z0-9-]*$`)},
	}
	if err := firstPatternFailure("job profile", required); err != nil {
		return err
	}
	if p.BootDiskGB <= 0 {
		return fmt.Errorf("job profile: boot_disk_gb %d must be positive", p.BootDiskGB)
	}
	if p.MaxRetryCount != 0 {
		return fmt.Errorf("job profile: max_retry_count %d must be 0; the controller owns retries", p.MaxRetryCount)
	}
	return nil
}
