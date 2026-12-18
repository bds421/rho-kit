package sqldb

import (
	"testing"

	"github.com/bds421/rho-kit/core/v2/redact"
)

// A configuration error is marked safe, so app.Main's "application error"
// log names the setting (error_message) instead of only a redacted type.
func TestConfigErrorsAreSafeToLog(t *testing.T) {
	for name, err := range map[string]error{
		"bad scheme":  errOf(ParseDSN("mysql://db.example.com/app")),
		"no host":     errOf(ParseDSN("postgres:///app")),
		"no database": errOf(ParseDSN("postgres://db.example.com")),
		"no user":     Fields{Database: Config{Host: "db.example.com", Port: 5432}}.Validate("APP"),
	} {
		if err == nil || redact.SafeMessages(err) != err.Error() {
			t.Errorf("%s: %v is not safe to log as a whole (safe: %q)", name, err, redact.SafeMessages(err))
		}
	}
}

func errOf[T any](_ T, err error) error { return err }
