package sqldb

import (
	"strings"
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

// A DSN is a secret: a mis-pasted one can put anything into a query
// parameter's name, so the safe message never names the parameter.
func TestARepeatedDSNParameterIsNotLogged(t *testing.T) {
	_, err := ParseDSN("postgres://db.example.com/app?s3cr3t-token=a&s3cr3t-token=b")
	if err == nil {
		t.Fatal("a repeated parameter is accepted")
	}
	if safe := redact.SafeMessages(err); safe == "" || strings.Contains(safe, "s3cr3t") || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("the repeated parameter's name is logged: safe %q, error %q", safe, err)
	}
}

func errOf[T any](_ T, err error) error { return err }
