package redis

import (
	"testing"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// A configuration error is marked safe, so app.Main's "application error"
// log names the setting (error_message) instead of only a redacted type.
func TestConfigErrorsAreSafeToLog(t *testing.T) {
	_, none := Config{}.Options()
	_, plaintext := Config{URL: "redis://cache.example.com:6379"}.Options()
	for name, err := range map[string]error{
		"no address": none,
		"plaintext":  plaintext,
		"bad scheme": ValidateRedisURL("REDIS_URL", "http://cache.example.com"),
		"empty URL":  ValidateRedisURL("REDIS_URL", ""),
	} {
		if err == nil || redact.SafeMessages(err) != err.Error() {
			t.Errorf("%s: %v is not safe to log as a whole (safe: %q)", name, err, redact.SafeMessages(err))
		}
	}
}
