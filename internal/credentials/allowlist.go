package credentials

import "os"

// Key is an opaque type for allowlisted environment variable names.
// The name field is unexported so no other package can construct an arbitrary Key.
type Key struct {
	name string
}

// String returns the underlying environment variable name.
func (k Key) String() string {
	return k.name
}

// Package-level Key constants for all reviewed and system environment variables.
var (
	// System environment keys
	KeyPath                    = Key{name: "PATH"}
	KeyHome                    = Key{name: "HOME"}
	KeyUser                    = Key{name: "USER"}
	KeyTmpdir                  = Key{name: "TMPDIR"}
	KeyXdgRuntimeDir           = Key{name: "XDG_RUNTIME_DIR"}
	KeyBatchMachineType        = Key{name: "BATCH_MACHINE_TYPE"}
	KeyBatchTaskIndex          = Key{name: "BATCH_TASK_INDEX"}
	KeyWorkerImageDigest       = Key{name: "WORKER_IMAGE_DIGEST"}
	KeyProfileDigest           = Key{name: "PROFILE_DIGEST"}
	KeyPrek                    = Key{name: "PREK"}
	KeyBuildWorkspaceDirectory = Key{name: "BUILD_WORKSPACE_DIRECTORY"}
	KeyBuildWorkingDirectory   = Key{name: "BUILD_WORKING_DIRECTORY"}

	// Reviewed FACTORY_* environment keys
	KeyFactoryTargetAllowlistPath      = Key{name: "FACTORY_TARGET_ALLOWLIST_PATH"}
	KeyFactoryTargetPolicy             = Key{name: "FACTORY_TARGET_POLICY"}
	KeyFactoryLocalStart               = Key{name: "FACTORY_LOCAL_START"}
	KeyFactoryObjectSocket             = Key{name: "FACTORY_OBJECT_SOCKET"}
	KeyFactoryRequestURL               = Key{name: "FACTORY_REQUEST_URL"}
	KeyFactoryRequestSHA256            = Key{name: "FACTORY_REQUEST_SHA256"}
	KeyFactoryCredentialsURL           = Key{name: "FACTORY_CREDENTIALS_URL"}
	KeyFactoryRelease                  = Key{name: "FACTORY_RELEASE"}
	KeyFactoryTelemetryConfig          = Key{name: "FACTORY_TELEMETRY_CONFIG"}
	KeyFactoryProject                  = Key{name: "FACTORY_PROJECT"}
	KeyFactoryRegion                   = Key{name: "FACTORY_REGION"}
	KeyFactoryStateBucket              = Key{name: "FACTORY_STATE_BUCKET"}
	KeyFactoryArtifactsBucket          = Key{name: "FACTORY_ARTIFACTS_BUCKET"}
	KeyFactoryWorkerImage              = Key{name: "FACTORY_WORKER_IMAGE"}
	KeyFactoryWorkerServiceAccount     = Key{name: "FACTORY_WORKER_SERVICE_ACCOUNT"}
	KeyFactoryModelParentSecret        = Key{name: "FACTORY_MODEL_PARENT_SECRET"}
	KeyFactoryReaderAppID              = Key{name: "FACTORY_READER_APP_ID"}
	KeyFactoryReaderAppKeySecret       = Key{name: "FACTORY_READER_APP_KEY_SECRET"}
	KeyFactoryControllerServiceAccount = Key{name: "FACTORY_CONTROLLER_SERVICE_ACCOUNT"}
	KeyFactoryProfilePath              = Key{name: "FACTORY_PROFILE_PATH"}
	KeyFactoryRubricPath               = Key{name: "FACTORY_RUBRIC_PATH"}
	KeyFactoryTenantsDir               = Key{name: "FACTORY_TENANTS_DIR"}
	KeyFactoryAgentModel               = Key{name: "FACTORY_AGENT_MODEL"}
	KeyFactoryPublisherAppID           = Key{name: "FACTORY_PUBLISHER_APP_ID"}
	KeyFactoryPublisherAppKeySecret    = Key{name: "FACTORY_PUBLISHER_APP_KEY_SECRET"}
	KeyFactoryRecordingPublisherJob    = Key{name: "FACTORY_RECORDING_PUBLISHER_JOB"}
	KeyFactoryPollerMaxDispatch        = Key{name: "FACTORY_POLLER_MAX_DISPATCH"}
)

// ReviewedFactoryEnvAllowlist is the authoritative, reviewed set of FACTORY_*
// environment variables permitted across production components.
var ReviewedFactoryEnvAllowlist = map[string]bool{
	"FACTORY_TARGET_ALLOWLIST_PATH":      true,
	"FACTORY_TARGET_POLICY":              true,
	"FACTORY_LOCAL_START":                true,
	"FACTORY_OBJECT_SOCKET":              true,
	"FACTORY_REQUEST_URL":                true,
	"FACTORY_REQUEST_SHA256":             true,
	"FACTORY_CREDENTIALS_URL":            true,
	"FACTORY_RELEASE":                    true,
	"FACTORY_TELEMETRY_CONFIG":           true,
	"FACTORY_PROJECT":                    true,
	"FACTORY_REGION":                     true,
	"FACTORY_STATE_BUCKET":               true,
	"FACTORY_ARTIFACTS_BUCKET":           true,
	"FACTORY_WORKER_IMAGE":               true,
	"FACTORY_WORKER_SERVICE_ACCOUNT":     true,
	"FACTORY_MODEL_PARENT_SECRET":        true,
	"FACTORY_READER_APP_ID":              true,
	"FACTORY_READER_APP_KEY_SECRET":      true,
	"FACTORY_CONTROLLER_SERVICE_ACCOUNT": true,
	"FACTORY_PROFILE_PATH":               true,
	"FACTORY_RUBRIC_PATH":                true,
	"FACTORY_TENANTS_DIR":                true,
	"FACTORY_AGENT_MODEL":                true,
	"FACTORY_PUBLISHER_APP_ID":           true,
	"FACTORY_PUBLISHER_APP_KEY_SECRET":   true,
	"FACTORY_RECORDING_PUBLISHER_JOB":    true,
	"FACTORY_POLLER_MAX_DISPATCH":        true,
}

// Getenv retrieves the value of the environment variable named by k.
// All production environment access is centralized through internal/credentials.
func Getenv(k Key) string {
	if k.name == "" {
		return ""
	}
	return os.Getenv(k.name)
}

// LookupEnv retrieves the value of the environment variable named by k.
func LookupEnv(k Key) (string, bool) {
	if k.name == "" {
		return "", false
	}
	return os.LookupEnv(k.name)
}
