// Package credentials prepares and withdraws the per-attempt capability
// bundle a worker receives, per specs/002-single-worker-batch-pilot/
// contracts/infrastructure.md *Credential handoff* and contracts/job.md
// *Rendering* (FR-007, FR-026).
//
// There is no token endpoint and no broker: the worker service account has
// no grant anywhere, and everything it may read or write is a bearer
// capability that exists only in one job's environment. Prepare writes
// the task inputs `task/spec.md`, `task/issue.md` and (review)
// `task/rubric.md`, `attempts/{item}/{epoch}/source.bundle` (streamed, never
// held in memory whole), `request.binpb` and `credentials.json` into the
// artifacts bucket and returns the three FACTORY_* values; Cleanup deletes the objects and revokes the model child
// key at terminal observation. The child key is written into
// credentials.json and nowhere else: never returned, never logged.
package credentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/selamy-labs/software-factory-engine/internal/store"
	factoryv1 "github.com/selamy-labs/software-factory-engine/proto/selamy/factory/v1"
)

// Grace is added to queue bound + run bound for every credential lifetime
// (100 min for D10).
const Grace = 10 * time.Minute

// ModelRouteNone is the route of the fixture worker and the scripted
// critic; no child key is minted for it.
const ModelRouteNone = "none"

// DefaultLogObjects are the log objects the launcher may upload, relative
// to the attempt prefix. Signed PUT URLs are per object, so the set is
// fixed here rather than a wildcard.
var DefaultLogObjects = []string{"logs/launcher.log", "logs/worker.log"}

// Errors of the package.
var (
	ErrInvalidInput = errors.New("credentials: invalid input")
	ErrInvalidDeps  = errors.New("credentials: invalid preparer")
	// ErrAdmittedInput marks an ErrInvalidInput that is the item's own:
	// its admitted spec or issue body is missing or does not hash to the
	// pin intake recorded. No retry or release can cure it. A rubric that
	// does not match the controller's pin is the release's fault and does
	// not carry it.
	ErrAdmittedInput = errors.New("credentials: admitted input does not match its pin")
)

// Object names under the artifacts bucket.

// AttemptPrefix is `attempts/{item}/{epoch}/`.
func AttemptPrefix(item string, epoch int64) string {
	return fmt.Sprintf("attempts/%s/%d/", item, epoch)
}

// RequestObject is the worker's copy of the JobRequest.
func RequestObject(item string, epoch int64) string {
	return AttemptPrefix(item, epoch) + "request.binpb"
}

// CredentialsObject holds the capability bundle.
func CredentialsObject(item string, epoch int64) string {
	return AttemptPrefix(item, epoch) + "credentials.json"
}

// BundleObject is the git bundle at parent_sha.
func BundleObject(item string, epoch int64) string {
	return AttemptPrefix(item, epoch) + "source.bundle"
}

// ManifestObject is the worker's upload target for manifest.json.
func ManifestObject(item string, epoch int64) string {
	return AttemptPrefix(item, epoch) + "manifest.json"
}

// Task input names, relative to the attempt prefix. The controller writes
// each as an attempt-scoped object and signs a GET for it in
// credentials.json `task_urls`; the launcher never reads them from the
// clone of the target repository.
const (
	TaskSpec   = "task/spec.md"
	TaskRubric = "task/rubric.md"
	TaskIssue  = "task/issue.md"
)

// TaskObject is `attempts/{item}/{epoch}/{name}` for a task input name.
func TaskObject(item string, epoch int64, name string) string {
	return AttemptPrefix(item, epoch) + name
}

// IssueObject is the state-bucket object `items/{item}/issue.md`: the
// issue body exactly as intake admitted it, whose SHA-256 is the item's
// `issue_body_sha256`. Intake writes it at admission (create-only) and
// nothing rewrites it; Prepare copies it into the attempt.
func IssueObject(item string) string {
	return "items/" + ItemID(item) + "/issue.md"
}

// SpecObject is the state-bucket object `items/{item}/spec.md`: the pinned
// specification exactly as the operator's checkout held it at admission,
// whose SHA-256 is the item's `spec_sha256`. Intake writes it (create-only)
// and nothing rewrites it; Prepare copies it into the attempt, so a
// controller released from another revision still delivers the spec the
// item was admitted under.
func SpecObject(item string) string {
	return "items/" + ItemID(item) + "/spec.md"
}

// ItemID strips the `items/` prefix of an item resource name.
func ItemID(name string) string { return strings.TrimPrefix(name, "items/") }

// Signer produces V4 signed URLs with the controller's own identity.
type Signer interface {
	// SignedURL signs one HTTP method on one object until expiry.
	SignedURL(object, method string, expiry time.Time) (string, error)
}

// SourceBundler produces a git bundle of a repository at a commit through
// the reader App (server side; the worker holds no GitHub credential). The
// bundle is returned as a stream (up to hundreds of MiB) that Prepare
// copies into the artifacts bucket; Close releases whatever backs it.
type SourceBundler interface {
	Bundle(ctx context.Context, repository, sha string) (io.ReadCloser, error)
}

// ModelKeys mints and revokes per-attempt child keys of a parent model key
// named by Secret Manager reference.
type ModelKeys interface {
	// MintChild returns the child key and its revocation ID. The key is
	// written into credentials.json and nowhere else.
	MintChild(ctx context.Context, parentSecret string, creditMicros int64, ttl time.Duration) (key, id string, err error)
	// Revoke withdraws a child key. Revoking an unknown or already revoked
	// ID is a no-op.
	Revoke(ctx context.Context, id string) error
}

// TenantTrailers is what a tenant policy (`infra/profiles/tenants/
// {owner}.json`) requires of every factory commit's trailer block: the
// keys of `commit_trailers` and the exact `co_authored_by` text.
type TenantTrailers struct {
	// CommitAuthorName and CommitAuthorEmail bind both Git signatures.
	CommitAuthorName  string
	CommitAuthorEmail string
	Keys              []string
	CoAuthoredBy      string
}

// Tenants yields a repository owner's trailer requirements.
type Tenants interface {
	Trailers(owner string) (TenantTrailers, error)
}

// Task is the controller's source of every attempt's task inputs and
// output policy: the review rubric baked into its image, the state bucket
// holding each item's admitted issue body and spec (IssueObject,
// SpecObject), the tenant policies and the agent model of the release. The
// controller renders the request's pins and policy from it, and Prepare
// writes the bytes as attempt-scoped objects after checking them against
// those pins.
type Task struct {
	// Rubric is the review rubric's bytes.
	Rubric []byte
	// Admitted is the state bucket, which holds the admitted copies.
	Admitted store.Store
	// Tenants yields the trailer policy of a repository owner.
	Tenants Tenants
	// AgentModel is the `provider/model` rendered into every
	// `model_route: openrouter` request.
	AgentModel string
}

// Validate reports the first missing task source.
func (t *Task) Validate() error {
	switch {
	case t == nil:
		return fmt.Errorf("%w: Task is nil", ErrInvalidDeps)
	case len(t.Rubric) == 0:
		return fmt.Errorf("%w: Task rubric bytes are required", ErrInvalidDeps)
	case t.Admitted == nil:
		return fmt.Errorf("%w: Task.Admitted is nil", ErrInvalidDeps)
	case t.Tenants == nil:
		return fmt.Errorf("%w: Task.Tenants is nil", ErrInvalidDeps)
	}
	return nil
}

// Preparer builds and withdraws capability bundles.
type Preparer struct {
	// Artifacts is the artifacts bucket.
	Artifacts store.Store
	Signer    Signer
	Bundler   SourceBundler
	Keys      ModelKeys
	Now       func() time.Time
	// Task is the source of the attempt's task inputs. Prepare refuses
	// without it; Cleanup does not need it.
	Task *Task
	// LogObjects are the log objects to sign for upload; nil means
	// DefaultLogObjects.
	LogObjects []string
}

func (p *Preparer) validate() error {
	switch {
	case p == nil:
		return fmt.Errorf("%w: nil", ErrInvalidDeps)
	case p.Artifacts == nil:
		return fmt.Errorf("%w: Artifacts is nil", ErrInvalidDeps)
	case p.Signer == nil:
		return fmt.Errorf("%w: Signer is nil", ErrInvalidDeps)
	case p.Bundler == nil:
		return fmt.Errorf("%w: Bundler is nil", ErrInvalidDeps)
	case p.Keys == nil:
		return fmt.Errorf("%w: Keys is nil", ErrInvalidDeps)
	case p.Now == nil:
		return fmt.Errorf("%w: Now is nil", ErrInvalidDeps)
	}
	return nil
}

func (p *Preparer) logObjects() []string {
	if p.LogObjects == nil {
		return DefaultLogObjects
	}
	return p.LogObjects
}

// Input is what Prepare needs: the rendered request (item, epoch,
// repository, parent_sha, bounds, model route and key reference), the
// credit the child key is capped at and what the attempt is delivered:
// for a work attempt the rendered feedback.json, for a review attempt the
// critic's own earlier findings.
type Input struct {
	Request           *factoryv1.JobRequest
	ModelCreditMicros int64
	// Feedback is what the attempt is delivered, verbatim, and must be
	// valid JSON; nil delivers nothing. For a work attempt it is
	// feedback.json (feedback.RenderDelivery of its claimed items), the
	// `feedback` member of credentials.json. For a review attempt it is
	// the critic's own earlier findings (review.RenderEarlierFindings),
	// the `critic_findings` member: a review attempt never carries
	// feedback (critic independence, contracts/review.md).
	Feedback []byte
}

func (in Input) validate() error {
	r := in.Request
	switch {
	case r == nil:
		return fmt.Errorf("%w: nil request", ErrInvalidInput)
	case ItemID(r.GetItem()) == "" || r.GetEpoch() <= 0:
		return fmt.Errorf("%w: item %q epoch %d", ErrInvalidInput, r.GetItem(), r.GetEpoch())
	case r.GetRepository() == "" || r.GetParentSha() == "":
		return fmt.Errorf("%w: repository %q parent_sha %q", ErrInvalidInput, r.GetRepository(), r.GetParentSha())
	case r.GetQueueBound() == nil || r.GetRunBound() == nil:
		return fmt.Errorf("%w: bounds are required", ErrInvalidInput)
	case r.GetModelRoute() != ModelRouteNone && r.GetModelKey().GetSecret() == "":
		return fmt.Errorf("%w: model_route %q needs model_key", ErrInvalidInput, r.GetModelRoute())
	case r.GetModelRoute() != ModelRouteNone && in.ModelCreditMicros <= 0:
		return fmt.Errorf("%w: model credit %d", ErrInvalidInput, in.ModelCreditMicros)
	case in.Feedback != nil && !json.Valid(in.Feedback):
		return fmt.Errorf("%w: feedback is not JSON", ErrInvalidInput)
	}
	return validatePins(r)
}

// validatePins checks every task input the attempt receives is pinned to
// its attempt object with a digest.
func validatePins(r *factoryv1.JobRequest) error {
	item, epoch := ItemID(r.GetItem()), r.GetEpoch()
	for _, pin := range taskPins(r) {
		if pin.file.GetObject() != TaskObject(item, epoch, pin.name) || pin.file.GetSha256() == "" {
			return fmt.Errorf("%w: %s is not pinned to %s", ErrInvalidInput, pin.name, TaskObject(item, epoch, pin.name))
		}
	}
	return nil
}

// taskPin is one task input of a request with its attempt-relative name.
type taskPin struct {
	name string
	file *factoryv1.PinnedFile
}

// taskPins are the inputs a request delivers: spec and issue always, the
// rubric for a review.
func taskPins(r *factoryv1.JobRequest) []taskPin {
	pins := []taskPin{{TaskSpec, r.GetSpec()}, {TaskIssue, r.GetIssue()}}
	if r.GetKind() == factoryv1.Attempt_KIND_REVIEW {
		pins = append(pins, taskPin{TaskRubric, r.GetRubric()})
	}
	return pins
}

// Lifetime is queue bound + run bound + Grace.
func Lifetime(r *factoryv1.JobRequest) time.Duration {
	return r.GetQueueBound().AsDuration() + r.GetRunBound().AsDuration() + Grace
}

// Env are the three values the Batch job's environment carries
// (contracts/job.md, *Rendering*).
type Env struct {
	RequestURL     string
	RequestSHA256  string
	CredentialsURL string
}

// Map renders Env as the job environment variables.
func (e Env) Map() map[string]string {
	return map[string]string{
		"FACTORY_REQUEST_URL":     e.RequestURL,
		"FACTORY_REQUEST_SHA256":  e.RequestSHA256,
		"FACTORY_CREDENTIALS_URL": e.CredentialsURL,
	}
}

// Bundle is the content of credentials.json.
type Bundle struct {
	// Epoch is stamped so the launcher can refuse a mismatch with the
	// request (I2).
	Epoch int64 `json:"epoch"`
	// SourceBundleURL is the signed GET for source.bundle.
	SourceBundleURL string `json:"source_bundle_url"`
	// ModelKey is the child key; empty for `model_route: none`.
	ModelKey string `json:"model_key,omitempty"`
	// ModelKeyID is the child key's revocation ID, read back by Cleanup.
	ModelKeyID string `json:"model_key_id,omitempty"`
	// ModelCreditMicros is the child key's credit cap.
	ModelCreditMicros int64 `json:"model_credit_micros,omitempty"`
	// ManifestUploadURL is the signed PUT for manifest.json.
	ManifestUploadURL string `json:"manifest_upload_url"`
	// LogUploadURLs are the signed PUTs for each log object, keyed by the
	// object's path relative to the attempt prefix.
	LogUploadURLs map[string]string `json:"log_upload_urls"`
	// ExpireTime is when every URL and the key expire.
	ExpireTime time.Time `json:"expire_time"`
	// Feedback is the attempt's feedback.json, a JSON array of quoted
	// items; absent for a review attempt (and when the caller passed
	// none).
	Feedback json.RawMessage `json:"feedback,omitempty"`
	// CriticFindings are a review attempt's own earlier findings on the
	// item (review.RenderEarlierFindings); absent for a work attempt and
	// before the item's first receipt.
	CriticFindings json.RawMessage `json:"critic_findings,omitempty"`
	// TaskURLs are the signed GETs for the task inputs, keyed by their
	// name relative to the attempt prefix (TaskSpec, TaskIssue and, for a
	// review, TaskRubric).
	TaskURLs map[string]string `json:"task_urls"`
}

// Prepare writes the task inputs, the bundle, the request and
// credentials.json for the attempt and returns the job environment.
// Objects are replaced so a Prepare retried for the same epoch succeeds.
// The task inputs are checked against their pins first: a mismatch or a
// missing admitted copy is ErrInvalidInput, deterministic for the item, and
// is refused before the source bundle (the expensive fetch) is touched. On
// any failure after the child key was minted the key is revoked.
func (p *Preparer) Prepare(ctx context.Context, in Input) (Env, error) {
	if err := p.validate(); err != nil {
		return Env{}, err
	}
	if err := p.Task.Validate(); err != nil {
		return Env{}, err
	}
	if err := in.validate(); err != nil {
		return Env{}, err
	}
	r := in.Request
	item, epoch := ItemID(r.GetItem()), r.GetEpoch()
	expiry := p.Now().Add(Lifetime(r))
	if err := p.writeTask(ctx, r); err != nil {
		return Env{}, err
	}
	if err := p.writeBundle(ctx, r, item, epoch); err != nil {
		return Env{}, err
	}
	key, keyID, err := p.mint(ctx, in, expiry)
	if err != nil {
		return Env{}, err
	}
	env, err := p.writeCredentialsAndRequest(ctx, in, item, epoch, expiry, key, keyID)
	if err != nil {
		if keyID != "" {
			_ = p.Keys.Revoke(ctx, keyID)
		}
		return Env{}, err
	}
	return env, nil
}

// writeBundle streams the source bundle into its attempt object. The
// object is replaced by delete-then-create (a Get to learn its generation
// would read the whole bundle back), which is safe because only the claim
// holding the slot for this epoch writes it.
func (p *Preparer) writeBundle(ctx context.Context, r *factoryv1.JobRequest, item string, epoch int64) error {
	bundle, err := p.Bundler.Bundle(ctx, r.GetRepository(), r.GetParentSha())
	if err != nil {
		return fmt.Errorf("credentials: bundle %s@%s: %w", r.GetRepository(), r.GetParentSha(), err)
	}
	defer func() { _ = bundle.Close() }()
	name := BundleObject(item, epoch)
	if err := p.Artifacts.Delete(ctx, name, 0); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("credentials: replace %s: %w", name, err)
	}
	if _, err := store.PutFrom(ctx, p.Artifacts, name, bundle, 0); err != nil {
		return fmt.Errorf("credentials: write %s: %w", name, err)
	}
	return nil
}

// admittedSources are the state-bucket copies intake wrote for an item,
// by task input name.
var admittedSources = map[string]func(item string) string{
	TaskSpec:  SpecObject,
	TaskIssue: IssueObject,
}

// writeTask writes each task input the request pins as its attempt
// object, after checking the bytes hash to the pin: the admitted spec
// against `spec_sha256`, the admitted issue body against
// `issue_body_sha256`, and the baked rubric against the controller's rubric
// pin. A mismatch, or an admitted copy that does not exist, is an admission
// fault (ErrInvalidInput and ErrAdmittedInput) that no retry can cure; a
// rubric mismatch is the release's (ErrInvalidInput only). Either way
// nothing more is written for the attempt.
func (p *Preparer) writeTask(ctx context.Context, r *factoryv1.JobRequest) error {
	item := ItemID(r.GetItem())
	for _, pin := range taskPins(r) {
		data, err := p.taskSource(ctx, item, pin.name)
		if err != nil {
			return err
		}
		if digest := sha256Hex(data); digest != pin.file.GetSha256() {
			return fmt.Errorf("%w: %s hashes to %s, the request pins %s", inputFault(pin.name), pin.name, digest, pin.file.GetSha256())
		}
		if err := upsert(ctx, p.Artifacts, pin.file.GetObject(), data); err != nil {
			return err
		}
	}
	return nil
}

// taskSource returns the bytes of one task input: the rubric from the
// release, the spec and issue from their admitted copies.
func (p *Preparer) taskSource(ctx context.Context, item, name string) ([]byte, error) {
	object, admitted := admittedSources[name]
	if !admitted {
		return p.Task.Rubric, nil
	}
	data, _, err := p.Task.Admitted.Get(ctx, object(item))
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w: the admitted %s does not exist", ErrInvalidInput, ErrAdmittedInput, object(item))
	}
	if err != nil {
		return nil, fmt.Errorf("credentials: read %s: %w", object(item), err)
	}
	return data, nil
}

// inputFault is the error a task input that does not match its pin
// wraps: ErrInvalidInput, plus ErrAdmittedInput for an admitted copy (the
// item's own fault) but not for the release's rubric.
func inputFault(name string) error {
	if _, admitted := admittedSources[name]; admitted {
		return fmt.Errorf("%w: %w", ErrInvalidInput, ErrAdmittedInput)
	}
	return ErrInvalidInput
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (p *Preparer) mint(ctx context.Context, in Input, expiry time.Time) (key, id string, err error) {
	if in.Request.GetModelRoute() == ModelRouteNone {
		return "", "", nil
	}
	key, id, err = p.Keys.MintChild(ctx, in.Request.GetModelKey().GetSecret(), in.ModelCreditMicros, expiry.Sub(p.Now()))
	if err != nil {
		return "", "", fmt.Errorf("credentials: mint child key: %w", err)
	}
	return key, id, nil
}

func (p *Preparer) writeCredentialsAndRequest(ctx context.Context, in Input, item string, epoch int64, expiry time.Time, key, keyID string) (Env, error) {
	bundle, err := p.signBundle(item, epoch, expiry, key, keyID, in)
	if err != nil {
		return Env{}, err
	}
	credentialsJSON, err := json.Marshal(bundle)
	if err != nil {
		return Env{}, fmt.Errorf("credentials: marshal: %w", err)
	}
	if err := upsert(ctx, p.Artifacts, CredentialsObject(item, epoch), credentialsJSON); err != nil {
		return Env{}, err
	}
	requestBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(in.Request)
	if err != nil {
		return Env{}, fmt.Errorf("credentials: marshal request: %w", err)
	}
	if err := upsert(ctx, p.Artifacts, RequestObject(item, epoch), requestBytes); err != nil {
		return Env{}, err
	}
	requestURL, err := p.Signer.SignedURL(RequestObject(item, epoch), http.MethodGet, expiry)
	if err != nil {
		return Env{}, fmt.Errorf("credentials: sign request: %w", err)
	}
	credentialsURL, err := p.Signer.SignedURL(CredentialsObject(item, epoch), http.MethodGet, expiry)
	if err != nil {
		return Env{}, fmt.Errorf("credentials: sign credentials: %w", err)
	}
	return Env{RequestURL: requestURL, RequestSHA256: sha256Hex(requestBytes), CredentialsURL: credentialsURL}, nil
}

func (p *Preparer) signBundle(item string, epoch int64, expiry time.Time, key, keyID string, in Input) (Bundle, error) {
	b := Bundle{
		Epoch: epoch, ModelKey: key, ModelKeyID: keyID, ExpireTime: expiry,
		LogUploadURLs: map[string]string{}, TaskURLs: map[string]string{},
	}
	if in.Request.GetKind() == factoryv1.Attempt_KIND_REVIEW {
		b.CriticFindings = json.RawMessage(in.Feedback)
	} else {
		b.Feedback = json.RawMessage(in.Feedback)
	}
	if key != "" {
		b.ModelCreditMicros = in.ModelCreditMicros
	}
	var err error
	if b.SourceBundleURL, err = p.Signer.SignedURL(BundleObject(item, epoch), http.MethodGet, expiry); err != nil {
		return Bundle{}, fmt.Errorf("credentials: sign bundle: %w", err)
	}
	if b.ManifestUploadURL, err = p.Signer.SignedURL(ManifestObject(item, epoch), http.MethodPut, expiry); err != nil {
		return Bundle{}, fmt.Errorf("credentials: sign manifest: %w", err)
	}
	for _, pin := range taskPins(in.Request) {
		if b.TaskURLs[pin.name], err = p.Signer.SignedURL(pin.file.GetObject(), http.MethodGet, expiry); err != nil {
			return Bundle{}, fmt.Errorf("credentials: sign %s: %w", pin.name, err)
		}
	}
	for _, log := range p.logObjects() {
		if b.LogUploadURLs[log], err = p.Signer.SignedURL(AttemptPrefix(item, epoch)+log, http.MethodPut, expiry); err != nil {
			return Bundle{}, fmt.Errorf("credentials: sign %s: %w", log, err)
		}
	}
	return b, nil
}

// upsert writes data whatever the object's current generation, in one CAS
// against the generation read (a concurrent writer of the same attempt
// object is a bug the caller learns about as a precondition failure).
func upsert(ctx context.Context, s store.Store, name string, data []byte) error {
	_, gen, err := s.Get(ctx, name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("credentials: read %s: %w", name, err)
	}
	if _, err := s.Put(ctx, name, data, gen); err != nil {
		return fmt.Errorf("credentials: write %s: %w", name, err)
	}
	return nil
}

// Cleanup revokes the attempt's child key and deletes credentials.json,
// source.bundle, request.binpb and the task inputs. It is idempotent: objects already gone
// are fine, and a second call revokes nothing.
func (p *Preparer) Cleanup(ctx context.Context, item string, epoch int64) error {
	if err := p.validate(); err != nil {
		return err
	}
	item = ItemID(item)
	data, _, err := p.Artifacts.Get(ctx, CredentialsObject(item, epoch))
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return fmt.Errorf("credentials: read credentials: %w", err)
	default:
		var b Bundle
		if err := json.Unmarshal(data, &b); err != nil {
			return fmt.Errorf("credentials: decode credentials: %w", err)
		}
		if b.ModelKeyID != "" {
			if err := p.Keys.Revoke(ctx, b.ModelKeyID); err != nil {
				return fmt.Errorf("credentials: revoke child key: %w", err)
			}
		}
	}
	for _, name := range []string{
		CredentialsObject(item, epoch), BundleObject(item, epoch), RequestObject(item, epoch),
		TaskObject(item, epoch, TaskSpec), TaskObject(item, epoch, TaskRubric), TaskObject(item, epoch, TaskIssue),
	} {
		if err := p.Artifacts.Delete(ctx, name, 0); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("credentials: delete %s: %w", name, err)
		}
	}
	return nil
}
