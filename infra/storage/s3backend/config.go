package s3backend

import (
	"log/slog"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/bds421/rho-kit/core/v2/config"
	"github.com/bds421/rho-kit/core/v2/redact"
	"github.com/bds421/rho-kit/infra/v2/storage"
)

// Config holds AWS S3 connection settings.
type Config struct {
	Region                string
	Bucket                string
	Endpoint              string // empty for real AWS; set for localstack/minio
	ForcePathStyle        bool   // required for localstack and minio
	AllowInsecureEndpoint bool   // permits http:// endpoints for local emulators
	AccessKeyID           string
	SecretAccessKey       string
	UseDefaultCredentials bool

	// CredentialProvider overrides static access keys with an AWS SDK
	// provider. Use it for rotating STS, IAM-role, web-identity, or Vault-
	// backed credentials. It is mutually exclusive with AccessKeyID /
	// SecretAccessKey and UseDefaultCredentials to avoid ambiguous auth.
	CredentialProvider awssdk.CredentialsProvider

	// SSE controls server-side encryption applied to PutObject and signed
	// into presigned PUT URLs. Empty disables (the bucket may still apply
	// its default-encryption policy if configured). Recommended values
	// are "AES256" (S3-managed keys) or "aws:kms" (KMS-managed keys).
	//
	// Default: "AES256". The kit deliberately defaults to encryption-at-
	// rest because buckets without a default-encryption policy would
	// otherwise persist plaintext on PutObject — unacceptable for
	// SOC2/PCI workloads. Set to empty string to opt out (e.g. when the
	// bucket policy is the source of truth, the objects are encrypted
	// before they reach S3, or the S3 service has no SSE-S3);
	// [LoadConfig] takes [SSENone] for that, since an empty environment
	// variable counts as unset.
	SSE string

	// SSEKMSKeyID is the KMS key ID used when SSE = "aws:kms". Ignored
	// for SSE = "AES256". Required when SSE = "aws:kms".
	SSEKMSKeyID string

	// URLTemplate overrides the host portion of [Backend.URL] for
	// non-standard AWS partitions (China, GovCloud) or custom CDN domains.
	// Two placeholders are recognised: {bucket} and {region}. Both forms
	// resolve to a virtual-hosted-style URL.
	//
	// Examples:
	//   "https://{bucket}.s3.{region}.amazonaws.com.cn/" — China partition
	//   "https://{bucket}.s3.{region}.cloud-object-storage.appdomain.cloud/" — IBM
	//   "https://cdn.example.com/{bucket}/" — fronted by a CDN
	//
	// Empty falls back to "https://{bucket}.s3.{region}.amazonaws.com/"
	// (the global AWS partition default). Ignored when [Endpoint] is set
	// — custom endpoints already control the host directly.
	URLTemplate string
}

// LogValue implements slog.LogValuer to prevent logging credentials.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("region", c.Region),
		slog.Bool("bucket_configured", c.Bucket != ""),
		slog.Bool("endpoint_configured", c.Endpoint != ""),
		slog.Bool("url_template_configured", c.URLTemplate != ""),
		slog.Bool("force_path_style", c.ForcePathStyle),
		slog.Bool("allow_insecure_endpoint", c.AllowInsecureEndpoint),
		slog.Bool("access_key_id_configured", c.AccessKeyID != ""),
		slog.Bool("secret_access_key_configured", c.SecretAccessKey != ""),
		slog.Bool("use_default_credentials", c.UseDefaultCredentials),
		slog.Bool("credential_provider_configured", c.CredentialProvider != nil),
		slog.String("sse", c.SSE),
		slog.Bool("sse_kms_key_configured", c.SSEKMSKeyID != ""),
	)
}

// LoadConfig reads S3 settings from environment variables.
//
// Environment variables:
//   - STORAGE_S3_REGION (required, e.g. "eu-central-1")
//   - STORAGE_S3_BUCKET (required)
//   - STORAGE_S3_ENDPOINT (optional, for localstack/minio)
//   - STORAGE_S3_URL_TEMPLATE (optional, HTTPS public URL template)
//   - STORAGE_S3_FORCE_PATH_STYLE (optional bool, default false)
//   - STORAGE_S3_ALLOW_INSECURE_ENDPOINT (optional bool, default false)
//   - STORAGE_S3_USE_DEFAULT_CREDENTIALS (optional bool, default false)
//   - {envPrefix}_S3_ACCESS_KEY_ID (required)
//   - {envPrefix}_S3_SECRET_ACCESS_KEY (required, supports _FILE suffix)
//   - STORAGE_S3_SSE (optional, default "AES256"; "aws:kms", or [SSENone]
//     to send no server-side encryption header)
//   - STORAGE_S3_SSE_KMS_KEY_ID (required when STORAGE_S3_SSE=aws:kms)
func LoadConfig(envPrefix, environment string) (Config, error) {
	p := &config.Parser{}
	forcePathStyle := p.Bool("STORAGE_S3_FORCE_PATH_STYLE", false)
	allowInsecureEndpoint := p.Bool("STORAGE_S3_ALLOW_INSECURE_ENDPOINT", false)
	useDefaultCredentials := p.Bool("STORAGE_S3_USE_DEFAULT_CREDENTIALS", false)
	if err := p.Err(); err != nil {
		return Config{}, err
	}

	cfg := Config{
		Region:                config.Get("STORAGE_S3_REGION", ""),
		Bucket:                config.Get("STORAGE_S3_BUCKET", ""),
		Endpoint:              config.Get("STORAGE_S3_ENDPOINT", ""),
		URLTemplate:           config.Get("STORAGE_S3_URL_TEMPLATE", ""),
		ForcePathStyle:        forcePathStyle,
		AllowInsecureEndpoint: allowInsecureEndpoint,
		UseDefaultCredentials: useDefaultCredentials,
		AccessKeyID:           config.Get(envPrefix+"_S3_ACCESS_KEY_ID", ""),
		SecretAccessKey:       config.MustGetSecret(envPrefix+"_S3_SECRET_ACCESS_KEY", ""),
		SSE:                   loadSSE(),
		SSEKMSKeyID:           config.Get("STORAGE_S3_SSE_KMS_KEY_ID", ""),
	}

	if err := cfg.Validate(environment); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

// SSENone is the STORAGE_S3_SSE value that switches server-side
// encryption off. [config.Get] takes an empty variable as unset and
// returns the default, so the empty [Config.SSE] cannot be set from the
// environment.
const SSENone = "none"

// loadSSE reads STORAGE_S3_SSE, mapping [SSENone] to the empty opt-out.
func loadSSE() string {
	sse := config.Get("STORAGE_S3_SSE", "AES256")
	if sse == SSENone {
		return ""
	}
	return sse
}

// Validate checks that required S3 fields are present and credentials
// are not weak in non-development environments.
func (c Config) Validate(environment string) error {
	if c.Region == "" {
		return redact.Safe("STORAGE_S3_REGION is required")
	}
	if c.Bucket == "" {
		return redact.Safe("STORAGE_S3_BUCKET is required")
	}
	if err := c.validateCredentialSource(); err != nil {
		return err
	}
	if c.AllowInsecureEndpoint {
		if err := storage.ValidateEndpointURLAllowingInsecure("STORAGE_S3_ENDPOINT", c.Endpoint); err != nil {
			return err
		}
	} else if err := storage.ValidateEndpointURL("STORAGE_S3_ENDPOINT", c.Endpoint); err != nil {
		return err
	}
	if err := validateURLTemplate(c.URLTemplate, c.Bucket, c.Region); err != nil {
		return err
	}
	if err := validateSSEConfig(c); err != nil {
		return err
	}

	// Credential-strength check is unconditional — production-safe
	// defaults are the only mode.
	if c.CredentialProvider == nil && !c.UseDefaultCredentials {
		if err := config.RejectWeakCredential("S3_SECRET_ACCESS_KEY", c.SecretAccessKey); err != nil {
			return err
		}
	}
	_ = environment // accepted for API compatibility; no longer consulted

	return nil
}

func (c Config) validateCredentialSource() error {
	hasStatic := c.AccessKeyID != "" || c.SecretAccessKey != ""
	switch {
	case c.CredentialProvider != nil && c.UseDefaultCredentials:
		return redact.Safe("S3 CredentialProvider and UseDefaultCredentials are mutually exclusive")
	case c.CredentialProvider != nil && hasStatic:
		return redact.Safe("S3 CredentialProvider is mutually exclusive with static access keys")
	case c.UseDefaultCredentials && hasStatic:
		return redact.Safe("S3 UseDefaultCredentials is mutually exclusive with static access keys")
	case c.CredentialProvider != nil || c.UseDefaultCredentials:
		return nil
	}
	if c.AccessKeyID == "" {
		return redact.Safe("S3_ACCESS_KEY_ID is required")
	}
	if c.SecretAccessKey == "" {
		return redact.Safe("S3_SECRET_ACCESS_KEY is required")
	}
	return nil
}
