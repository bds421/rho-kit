package storage

import (
	"testing"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// An endpoint setting's error is marked safe, so app.Main's "application
// error" log names the setting (error_message); it names the variable,
// never the URL.
func TestEndpointErrorsAreSafeToLog(t *testing.T) {
	for name, raw := range map[string]string{
		"relative":    "storage.example.com/path",
		"credentials": "https://user:s3cr3t@storage.example.com",
		"query":       "https://storage.example.com/?token=s3cr3t",
		"plain http":  "http://storage.example.com",
		"bad scheme":  "ftp://storage.example.com",
	} {
		err := ValidateEndpointURL("STORAGE_S3_ENDPOINT", raw)
		if err == nil || redact.SafeMessages(err) != err.Error() {
			t.Errorf("%s: %v is not safe to log as a whole (safe: %q)", name, err, redact.SafeMessages(err))
		}
	}
}
