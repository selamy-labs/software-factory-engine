// Package telemetry exports bounded, payload-free diagnostics. Durable state,
// not telemetry, is the authority for custody, spend and business outcomes.
package telemetry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"
	"time"
)

// Config is resolved once at the command boundary. No inner package reads env.
// Pointer fields distinguish an absent option from explicit false and zero.
type Config struct {
	Enabled           *bool    `json:"enabled"`
	Endpoint          string   `json:"endpoint"`
	SampleRate        *float64 `json:"sample_rate"`
	QueueSize         int      `json:"queue_size"`
	BatchSize         int      `json:"batch_size"`
	ExportTimeoutMS   int      `json:"export_timeout_ms"`
	ExportIntervalMS  int      `json:"export_interval_ms"`
	ShutdownTimeoutMS int      `json:"shutdown_timeout_ms"`
}

const ConfigEnv = "FACTORY_TELEMETRY_CONFIG"
const maxConfigBytes = 4096

var identityPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:@/-]{0,127}$`)

// Parse accepts one strict JSON object. Absent configuration is explicitly off.
func Parse(raw string) (Config, error) {
	off := false
	if raw == "" {
		return Config{Enabled: &off}, nil
	}
	if len(raw) > maxConfigBytes {
		return Config{}, errors.New("telemetry config too large")
	}
	if err := uniqueKeys([]byte(raw)); err != nil {
		return Config{}, err
	}
	var c Config
	d := json.NewDecoder(bytes.NewBufferString(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return Config{}, errors.New("invalid telemetry config")
	}
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func uniqueKeys(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return errors.New("telemetry config must be an object")
	}
	seen := map[string]bool{}
	for d.More() {
		if err := readField(d, seen); err != nil {
			return err
		}
	}
	if _, err := d.Token(); err != nil {
		return errors.New("invalid telemetry object")
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing telemetry content")
	}
	return nil
}

func (c Config) validate() error {
	if c.Enabled == nil {
		return errors.New("enabled must be explicit")
	}
	if !*c.Enabled {
		return c.validateDisabled()
	}
	if c.SampleRate == nil {
		return errors.New("sample_rate must be explicit")
	}
	if *c.SampleRate < 0 || *c.SampleRate > 1 {
		return errors.New("invalid sample_rate")
	}
	if err := validEndpoint(c.Endpoint); err != nil {
		return err
	}
	return c.validateBounds()
}

func (c Config) validateDisabled() error {
	if c.Endpoint != "" || c.SampleRate != nil || c.QueueSize != 0 || c.BatchSize != 0 {
		return errors.New("disabled config contains active options")
	}
	if c.ExportTimeoutMS != 0 || c.ExportIntervalMS != 0 || c.ShutdownTimeoutMS != 0 {
		return errors.New("disabled config contains timing options")
	}
	return nil
}

func validEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return errors.New("invalid telemetry endpoint")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("telemetry requires HTTP/protobuf")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid telemetry endpoint authority")
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("endpoint must be a base URL")
	}
	return nil
}

func (c Config) validateBounds() error {
	if c.QueueSize < 1 || c.QueueSize > 4096 || c.BatchSize < 1 || c.BatchSize > c.QueueSize {
		return errors.New("invalid telemetry queue bounds")
	}
	for _, n := range []int{c.ExportTimeoutMS, c.ExportIntervalMS, c.ShutdownTimeoutMS} {
		if n < 1 || n > 5000 {
			return errors.New("telemetry timing must be 1..5000ms")
		}
	}
	return nil
}

func (c Config) digest() string {
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
func millis(n int) time.Duration { return time.Duration(n) * time.Millisecond }

var configKeys = map[string]bool{"enabled": true, "endpoint": true, "sample_rate": true, "queue_size": true, "batch_size": true, "export_timeout_ms": true, "export_interval_ms": true, "shutdown_timeout_ms": true}

func invalidKey(key string, seen map[string]bool) bool { return !configKeys[key] || seen[key] }

func readField(d *json.Decoder, seen map[string]bool) error {
	k, err := d.Token()
	if err != nil {
		return errors.New("invalid telemetry key")
	}
	key, _ := k.(string)
	if invalidKey(key, seen) {
		return errors.New("duplicate or unknown telemetry key")
	}
	seen[key] = true
	var value json.RawMessage
	if err := d.Decode(&value); err != nil {
		return errors.New("invalid telemetry value")
	}
	return nil
}
