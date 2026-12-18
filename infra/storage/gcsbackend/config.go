package gcsbackend

import (
	"log/slog"

	"google.golang.org/api/option"

	"github.com/bds421/rho-kit/core/v2/config"
	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/infra/v2/storage"
)

// Config holds Google Cloud Storage connection settings.
type Config struct {
	// Bucket is the GCS bucket name.
	Bucket string

	// ProjectID is the Google Cloud project ID.
	// Optional: the kit addresses buckets by name and does not pass
	// ProjectID into the storage client. Retained for operator metadata /
	// LogValue and for deployments that set STORAGE_GCS_PROJECT_ID for
	// consistency with other GCP tooling.
	ProjectID string

	// CredentialsFile is the path to a service account JSON key file.
	// Leave empty to use Application Default Credentials (ADC).
	CredentialsFile string

	// ClientOptions are appended to the google storage client options. Use
	// option.WithTokenSource or option.WithCredentialsJSON for advanced
	// credential flows; prefer empty CredentialsFile + ADC/workload identity
	// for production rotation.
	ClientOptions []option.ClientOption

	// Endpoint overrides the default GCS endpoint (for testing with fake-gcs-server).
	Endpoint string

	// AllowInsecureEndpoint permits http:// endpoints for local emulators.
	AllowInsecureEndpoint bool
}

// LogValue implements slog.LogValuer.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("bucket_configured", c.Bucket != ""),
		slog.Bool("project_id_configured", c.ProjectID != ""),
		slog.Bool("credentials_file_configured", c.CredentialsFile != ""),
		slog.Bool("client_options_configured", len(c.ClientOptions) > 0),
		slog.Bool("endpoint_configured", c.Endpoint != ""),
		slog.Bool("allow_insecure_endpoint", c.AllowInsecureEndpoint),
	)
}

// LoadConfig reads GCS settings from environment variables.
//
// Unlike azurebackend/s3backend/sftpbackend, whose LoadConfig takes
// (envPrefix, environment) parameters, gcsbackend reads a fixed set of
// STORAGE_GCS_* variables and takes no arguments. This divergence is
// intentional and preserved for backward compatibility; do not change the
// signature without a major-version bump.
//
// Environment variables:
//   - STORAGE_GCS_BUCKET (required)
//   - STORAGE_GCS_PROJECT_ID (optional; unused by the client, kept for metadata)
//   - STORAGE_GCS_CREDENTIALS_FILE (optional, path to service account JSON)
//   - STORAGE_GCS_ENDPOINT (optional, for testing)
//   - STORAGE_GCS_ALLOW_INSECURE_ENDPOINT (optional bool, default false)
func LoadConfig() (Config, error) {
	p := &config.Parser{}
	allowInsecureEndpoint := p.Bool("STORAGE_GCS_ALLOW_INSECURE_ENDPOINT", false)
	if err := p.Err(); err != nil {
		return Config{}, err
	}

	cfg := Config{
		Bucket:                config.Get("STORAGE_GCS_BUCKET", ""),
		ProjectID:             config.Get("STORAGE_GCS_PROJECT_ID", ""),
		CredentialsFile:       config.Get("STORAGE_GCS_CREDENTIALS_FILE", ""),
		Endpoint:              config.Get("STORAGE_GCS_ENDPOINT", ""),
		AllowInsecureEndpoint: allowInsecureEndpoint,
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// Validate checks that required GCS fields are present.
func (c Config) Validate() error {
	if c.Bucket == "" {
		return redact.Safe("STORAGE_GCS_BUCKET is required")
	}
	if c.AllowInsecureEndpoint {
		if err := storage.ValidateEndpointURLAllowingInsecure("STORAGE_GCS_ENDPOINT", c.Endpoint); err != nil {
			return err
		}
	} else if err := storage.ValidateEndpointURL("STORAGE_GCS_ENDPOINT", c.Endpoint); err != nil {
		return err
	}
	return nil
}
