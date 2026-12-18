package localbackend

import (
	"testing"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// A configuration error is marked safe, so app.Main's "application error"
// log names the setting (error_message) instead of only a redacted type.
func TestConfigErrorsAreSafeToLog(t *testing.T) {
	t.Setenv("STORAGE_LOCAL_ROOT", "")
	_, err := LoadLocalConfig()
	if err == nil || redact.SafeMessages(err) != err.Error() {
		t.Errorf("%v is not safe to log as a whole (safe: %q)", err, redact.SafeMessages(err))
	}
}
