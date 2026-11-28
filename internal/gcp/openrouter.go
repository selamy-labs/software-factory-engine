package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// DefaultOpenRouterBase is the OpenRouter API.
const DefaultOpenRouterBase = "https://openrouter.ai"

// maxLimitMicros bounds the per-key credit cap MintChild accepts (maxUsageUSD
// in micro-USD, well within IEEE-754 float64's 53-bit exact integer range).
const maxLimitMicros = int64(maxUsageUSD * 1e6)

// ModelKeys is the credentials.ModelKeys over OpenRouter's key management
// API (contracts/infrastructure.md *Credential handoff* step 2, research
// R4). The parent named by the SecretReference must be an OpenRouter
// *management* key: the `POST /api/v1/keys` and `DELETE /api/v1/keys/{hash}`
// endpoints refuse ordinary inference keys with 403. The parent is read
// per call and never stored, returned or logged.
//
// Provider semantics vs invoice exposure. Verifying the provider-reported
// `data.limit` proves only that OpenRouter recorded the requested per-key USD
// accounting cap (`credit_micros / 1e6` USD, with no periodic reset and no BYOK
// inclusion). It does not guarantee a hard real-time cut-off against concurrent
// in-flight requests settling past the cap, and it is distinct from actual
// invoice exposure (which also depends on account-level billing/auto-top-up
// settings and non-model compute spend).
//
// Telemetry. Calls thread the caller's context into HTTP requests without
// importing OpenTelemetry packages (internal/gcp has no OTel dependency in
// BUILD.bazel, and internal/telemetry OTEL-R4 filters span attributes to its
// fixed stage/outcome allowlist).
type ModelKeys struct {
	Secrets SecretReader
	// ParentSecret is the SecretReference of the management key Revoke
	// authenticates with: the port's Revoke carries only the child's hash,
	// and Cleanup runs in a later pass than MintChild, so the adapter is
	// bound to the pilot's one allowlisted parent
	// (infra/profiles/model-keys.json). MintChild uses the request's own
	// (allowlisted) reference.
	ParentSecret string
	// HTTP is the client; nil means http.DefaultClient.
	HTTP *http.Client
	// Base is the API; empty means DefaultOpenRouterBase.
	Base string
	// Now stamps the child's name and expiry; nil means time.Now.
	Now func() time.Time
}

// ErrParentKey is returned when the Secret Manager payload is empty.
var ErrParentKey = errors.New("gcp: parent model key is empty")

func (k *ModelKeys) validate() error {
	if k == nil || k.Secrets == nil {
		return fmt.Errorf("%w: model keys: Secrets is nil", ErrInvalidDeps)
	}
	return nil
}

func (k *ModelKeys) now() time.Time {
	if k.Now == nil {
		return time.Now()
	}
	return k.Now()
}

func (k *ModelKeys) base() string {
	if k.Base == "" {
		return DefaultOpenRouterBase
	}
	return k.Base
}

// childRequest is the documented create-key body: a name, a spending
// limit in USD (credit_micros / 1e6) and an ISO 8601 expiry with seconds.
type childRequest struct {
	Name      string  `json:"name"`
	Limit     float64 `json:"limit"`
	ExpiresAt string  `json:"expires_at"`
}

// openRouterKeyData captures the documented OpenRouter key metadata fields from
// `POST /api/v1/keys` and `GET /api/v1/keys/{hash}`. Raw JSON messages are used
// for all fields so a malformed sibling field never prevents decoding `hash`
// for fail-closed compensating revocation.
type openRouterKeyData struct {
	Hash               json.RawMessage `json:"hash"`
	Limit              json.RawMessage `json:"limit"`
	LimitRemaining     json.RawMessage `json:"limit_remaining"`
	LimitReset         json.RawMessage `json:"limit_reset"`
	IncludeBYOKInLimit json.RawMessage `json:"include_byok_in_limit"`
	Disabled           json.RawMessage `json:"disabled"`
	ExpiresAt          json.RawMessage `json:"expires_at"`
}

// MintChild implements credentials.ModelKeys. The key is `key` in the
// answer, the revocation ID `data.hash`. MintChild verifies the effective
// provider-reported cap from the create response (or via a `GET
// /api/v1/keys/{hash}` read-back when `data.limit` is omitted on creation).
// On any missing, null, mismatched, malformed or unverifiable cap, MintChild
// fails closed, attempts bounded compensating revocation of the newly created
// key hash, and withholds the key. If the 2xx create response body cannot be
// decoded as a JSON object or carries no string `data.hash`, no key is returned
// and the unrevokable key's lifetime on the provider is bounded by the
// mandatory `expires_at` TTL sent in the create request.
func (k *ModelKeys) MintChild(ctx context.Context, parentSecret string, creditMicros int64, ttl time.Duration) (string, string, error) {
	if err := k.validate(); err != nil {
		return "", "", err
	}
	if creditMicros <= 0 || creditMicros > maxLimitMicros || ttl <= 0 {
		return "", "", fmt.Errorf("%w: model keys: credit %d ttl %s", ErrInvalidDeps, creditMicros, ttl)
	}
	parent, err := k.parent(ctx, parentSecret)
	if err != nil {
		return "", "", err
	}
	now := k.now().UTC()
	in := childRequest{
		Name:      fmt.Sprintf("factory-attempt-%d", now.UnixNano()),
		Limit:     float64(creditMicros) / 1e6,
		ExpiresAt: now.Add(ttl).Format(time.RFC3339),
	}
	var out struct {
		Key  json.RawMessage   `json:"key"`
		Data openRouterKeyData `json:"data"`
	}
	err = postJSON(ctx, orDefault(k.HTTP), "openrouter", http.MethodPost, k.base()+"/api/v1/keys", parent, in, &out)
	key, keyOK := parseOptionalString(out.Key)
	hash, hashOK := parseOptionalString(out.Data.Hash)
	key, hash = strings.TrimSpace(key), strings.TrimSpace(hash)
	if err != nil {
		return "", "", k.failClosedMint(ctx, parent, key, hash, err)
	}
	if !keyOK || !hashOK || key == "" || hash == "" {
		return "", "", k.failClosedMint(ctx, parent, key, hash, fmt.Errorf("%w: openrouter: answer without key or hash", ErrRemote))
	}
	if err := k.verifyKeyCap(ctx, parent, hash, creditMicros, now, ttl, out.Data); err != nil {
		return "", "", k.failClosedMint(ctx, parent, key, hash, err)
	}
	return key, hash, nil
}

// failClosedMint performs bounded compensating revocation when a created key
// cannot be verified, joining any revocation error onto primary and redacting
// credentials before returning.
func (k *ModelKeys) failClosedMint(ctx context.Context, parent, childKey, hash string, primary error) error {
	if hash == "" {
		return redactError(primary, parent, childKey)
	}
	revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
	defer cancel()
	if revokeErr := k.deleteKey(revokeCtx, parent, hash); revokeErr != nil {
		primary = errors.Join(primary, fmt.Errorf("openrouter: revoke unverified key %s: %w", hash, revokeErr))
	}
	return redactError(primary, parent, childKey)
}

// verifyKeyCap validates the provider-reported cap and expiry from the create
// response, or reads back `GET /api/v1/keys/{hash}` if `limit` was omitted in create.
func (k *ModelKeys) verifyKeyCap(ctx context.Context, parent, hash string, wantMicros int64, now time.Time, ttl time.Duration, created openRouterKeyData) error {
	if err := validateKeyAttributes(hash, wantMicros, created); err != nil {
		return err
	}
	if len(bytes.TrimSpace(created.Limit)) > 0 {
		if err := validateExpiryValue(hash, now, ttl, created.ExpiresAt); err != nil {
			return err
		}
		return validateLimitValue(hash, wantMicros, created.Limit)
	}
	var readBack struct {
		Data openRouterKeyData `json:"data"`
	}
	if err := postJSON(ctx, orDefault(k.HTTP), "openrouter", http.MethodGet, k.base()+"/api/v1/keys/"+url.PathEscape(hash), parent, nil, &readBack); err != nil {
		return fmt.Errorf("openrouter: read back key %s: %w", hash, err)
	}
	gotHash, hashOK := parseOptionalString(readBack.Data.Hash)
	gotHash = strings.TrimSpace(gotHash)
	if !hashOK || (gotHash != "" && gotHash != hash) {
		return fmt.Errorf("%w: openrouter: key %s read-back hash mismatch %q", ErrRemote, hash, gotHash)
	}
	if err := validateKeyAttributes(hash, wantMicros, readBack.Data); err != nil {
		return err
	}
	if err := validateExpiryValue(hash, now, ttl, readBack.Data.ExpiresAt); err != nil {
		return err
	}
	return validateLimitValue(hash, wantMicros, readBack.Data.Limit)
}

func parseExpiryTime(raw json.RawMessage) (time.Time, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return time.Time{}, errors.New("missing or null expires_at")
	}
	var expStr string
	if err := json.Unmarshal(trimmed, &expStr); err == nil {
		if t, err := time.Parse(time.RFC3339, expStr); err == nil {
			return t, nil
		}
		if t, err := time.Parse(time.RFC3339Nano, expStr); err == nil {
			return t, nil
		}
		return time.Time{}, fmt.Errorf("malformed expires_at timestamp %q", expStr)
	}
	var expNum float64
	if err := json.Unmarshal(trimmed, &expNum); err != nil || math.IsNaN(expNum) || math.IsInf(expNum, 0) || expNum <= 0 {
		return time.Time{}, errors.New("malformed expires_at number")
	}
	if expNum > 1e11 {
		return time.UnixMilli(int64(expNum)), nil
	}
	sec := int64(expNum)
	nsec := int64((expNum - float64(sec)) * 1e9)
	return time.Unix(sec, nsec), nil
}

func validateExpiryValue(hash string, now time.Time, ttl time.Duration, raw json.RawMessage) error {
	expTime, err := parseExpiryTime(raw)
	if err != nil {
		return fmt.Errorf("%w: openrouter: key %s %w", ErrRemote, hash, err)
	}
	maxDeadline := now.Add(ttl).Add(2 * time.Second)
	if expTime.After(maxDeadline) {
		return fmt.Errorf("%w: openrouter: key %s expires_at %s is beyond requested TTL %s", ErrRemote, hash, expTime.UTC().Format(time.RFC3339), ttl)
	}
	return nil
}

// validateKeyAttributes checks auxiliary key attributes (`disabled`,
// `limit_reset`, `include_byok_in_limit`, `limit_remaining`) when present.
func validateKeyAttributes(hash string, wantMicros int64, d openRouterKeyData) error {
	if disabled, ok := parseOptionalBool(d.Disabled); !ok || disabled {
		return fmt.Errorf("%w: openrouter: key %s is disabled or has invalid disabled state", ErrRemote, hash)
	}
	if byok, ok := parseOptionalBool(d.IncludeBYOKInLimit); !ok || byok {
		return fmt.Errorf("%w: openrouter: key %s has invalid include_byok_in_limit", ErrRemote, hash)
	}
	if reset, ok := parseOptionalString(d.LimitReset); !ok || reset != "" {
		return fmt.Errorf("%w: openrouter: key %s has unexpected limit_reset", ErrRemote, hash)
	}
	if len(bytes.TrimSpace(d.LimitRemaining)) > 0 {
		if err := validateLimitValue(hash, wantMicros, d.LimitRemaining); err != nil {
			return fmt.Errorf("%w: openrouter: key %s invalid limit_remaining", ErrRemote, hash)
		}
	}
	return nil
}

func parseOptionalBool(raw json.RawMessage) (bool, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return false, true
	}
	var v bool
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return false, false
	}
	return v, true
}

func parseOptionalString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "", true
	}
	var v string
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return "", false
	}
	return v, true
}

// validateLimitValue verifies that raw is a finite positive USD number whose
// exact micro-USD value equals wantMicros with zero tolerance.
func validateLimitValue(hash string, wantMicros int64, raw json.RawMessage) error {
	gotMicros, ok := parseLimitMicros(raw)
	if !ok {
		return fmt.Errorf("%w: openrouter: key %s has missing, null or malformed limit", ErrRemote, hash)
	}
	if gotMicros != wantMicros {
		return fmt.Errorf("%w: openrouter: key %s limit %d micros does not match requested %d micros", ErrRemote, hash, gotMicros, wantMicros)
	}
	return nil
}

func parseLimitMicros(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return 0, false
	}
	var usd float64
	if err := json.Unmarshal(trimmed, &usd); err != nil {
		return 0, false
	}
	rat, ok := new(big.Rat).SetString(string(trimmed))
	if !ok {
		return 0, false
	}
	scaled := new(big.Rat).Mul(rat, big.NewRat(1_000_000, 1))
	if !scaled.IsInt() || scaled.Sign() <= 0 || scaled.Cmp(big.NewRat(maxLimitMicros, 1)) > 0 {
		return 0, false
	}
	return scaled.Num().Int64(), true
}

// Revoke implements credentials.ModelKeys with the ParentSecret management
// key. A hash OpenRouter no longer knows (404) is a no-op, as the port
// requires.
func (k *ModelKeys) Revoke(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: model keys: empty key hash", ErrInvalidDeps)
	}
	parent, err := k.management(ctx)
	if err != nil {
		return err
	}
	return redactError(k.deleteKey(ctx, parent, id), parent)
}

func (k *ModelKeys) deleteKey(ctx context.Context, parent, id string) error {
	var out struct {
		Deleted bool `json:"deleted"`
	}
	err := postJSON(ctx, orDefault(k.HTTP), "openrouter", http.MethodDelete, k.base()+"/api/v1/keys/"+url.PathEscape(id), parent, nil, &out)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !out.Deleted {
		return fmt.Errorf("%w: openrouter: key %s delete not acknowledged", ErrRemote, id)
	}
	return nil
}

// KeyUsage returns what OpenRouter has charged the child key with hash id,
// in micro-USD: `GET /api/v1/keys/{hash}` answers `data.usage` in USD. It
// is the controller's settlement source for model spend (the worker's own
// report is untrusted), so it must be read before Revoke. Any failure,
// including an unknown hash (ErrNotFound) or a usage that is not a finite
// non-negative number, is an error: the caller then settles the attempt at
// its full model credit rather than at a guess.
func (k *ModelKeys) KeyUsage(ctx context.Context, id string) (int64, error) {
	if id == "" {
		return 0, fmt.Errorf("%w: model keys: empty key hash", ErrInvalidDeps)
	}
	parent, err := k.management(ctx)
	if err != nil {
		return 0, err
	}
	var out struct {
		Data struct {
			Usage *float64 `json:"usage"`
		} `json:"data"`
	}
	if err := postJSON(ctx, orDefault(k.HTTP), "openrouter", http.MethodGet, k.base()+"/api/v1/keys/"+url.PathEscape(id), parent, nil, &out); err != nil {
		return 0, redactError(err, parent)
	}
	usage := out.Data.Usage
	if usage == nil || math.IsNaN(*usage) || *usage < 0 || *usage > maxUsageUSD {
		return 0, fmt.Errorf("%w: openrouter: key %s has no usable usage", ErrRemote, id)
	}
	return int64(math.Round(*usage * 1e6)), nil
}

// maxUsageUSD bounds a believable usage (and keeps the micro conversion
// inside int64).
const maxUsageUSD = 1e9

var openRouterSecretPattern = regexp.MustCompile(`sk-or-[A-Za-z0-9_-]+`)

type redactedError struct {
	err error
	msg string
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

type redactedMultiError struct {
	errs []error
	msg  string
}

func (e *redactedMultiError) Error() string   { return e.msg }
func (e *redactedMultiError) Unwrap() []error { return e.errs }

// redactError recursively scrubs known secret values and OpenRouter key tokens
// from error messages, joined error branches, and embedded *APIError bodies
// while preserving sentinel unwrapping.
func redactError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		redacted := make([]error, len(children))
		for i, child := range children {
			redacted[i] = redactError(child, secrets...)
		}
		return &redactedMultiError{errs: redacted, msg: scrubSecrets(err.Error(), secrets...)}
	}
	if apiErr, ok := err.(*APIError); ok {
		cp := *apiErr
		cp.Body = scrubSecrets(cp.Body, secrets...)
		return &cp
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return &redactedError{
			err: redactError(single.Unwrap(), secrets...),
			msg: scrubSecrets(err.Error(), secrets...),
		}
	}
	if scrubbed := scrubSecrets(err.Error(), secrets...); scrubbed != err.Error() {
		return errors.New(scrubbed)
	}
	return err
}

func scrubSecrets(s string, secrets ...string) string {
	for _, secret := range secrets {
		if trimmed := strings.TrimSpace(secret); trimmed != "" {
			s = strings.ReplaceAll(s, trimmed, "[REDACTED]")
		}
	}
	return openRouterSecretPattern.ReplaceAllString(s, "[REDACTED]")
}

// management reads the ParentSecret management key the key-management
// calls authenticate with.
func (k *ModelKeys) management(ctx context.Context) (string, error) {
	if err := k.validate(); err != nil {
		return "", err
	}
	if k.ParentSecret == "" {
		return "", fmt.Errorf("%w: model keys: ParentSecret is empty", ErrInvalidDeps)
	}
	return k.parent(ctx, k.ParentSecret)
}

func (k *ModelKeys) parent(ctx context.Context, secret string) (string, error) {
	data, err := k.Secrets.Read(ctx, secret)
	if err != nil {
		return "", fmt.Errorf("gcp: read parent key: %w", err)
	}
	parent := strings.TrimSpace(string(data))
	if parent == "" {
		return "", ErrParentKey
	}
	return parent, nil
}
