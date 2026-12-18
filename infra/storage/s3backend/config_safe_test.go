package s3backend

import (
	"testing"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// A configuration error is marked safe, so app.Main's "application error"
// log names the setting (error_message) instead of only a redacted type.
func TestConfigErrorsAreSafeToLog(t *testing.T) {
	for name, err := range map[string]error{
		"no region":      Config{}.Validate(""),
		"no bucket":      Config{Region: "eu-central-1"}.Validate(""),
		"unknown SSE":    validateSSEConfig(Config{SSE: "rot13"}),
		"KMS without id": validateSSEConfig(Config{SSE: "aws:kms"}),
		"bad template":   errOf(renderURLTemplate("https://{bucket}.example.com/{nope}", "b", "r")),
		"no bucket set":  errOf(NewContext(t.Context(), Config{})),
	} {
		if err == nil || redact.SafeMessages(err) != err.Error() {
			t.Errorf("%s: %v is not safe to log as a whole (safe: %q)", name, err, redact.SafeMessages(err))
		}
	}
}

func errOf[T any](_ T, err error) error { return err }
