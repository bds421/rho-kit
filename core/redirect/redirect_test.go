package redirect

import (
	"net/url"
	"testing"
)

func TestRelative(t *testing.T) {
	for target, want := range map[string]string{
		"/dashboard":             "/dashboard",
		"/dashboard?tab=billing": "/dashboard?tab=billing",
		"settings":               "settings",
		"#done":                  "#done",
	} {
		if got, ok := Relative(target); !ok || got != want {
			t.Errorf("Relative(%q) = %q, %v; want %q", target, got, ok, want)
		}
	}
	for _, target := range []string{
		"", "//evil.example", "/\\evil.example", "\\\\evil.example", "/%2F%2Fevil.example",
		"/%2fevil.example", "/%5Cevil.example", "https://evil.example/", "http:evil.example",
		"javascript:alert(1)", "//user@evil.example", " /home", "/home\n", "/ho me", "/%zz", "/\xff",
	} {
		if got, ok := Relative(target); ok {
			t.Errorf("Relative(%q) kept %q", target, got)
		}
	}
}

func TestSchemeRelative(t *testing.T) {
	for raw, want := range map[string]bool{"/a": false, "a//b": false, "/%2F/x": true, "/\\x": true} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := SchemeRelative(u); got != want {
			t.Errorf("SchemeRelative(%q) = %v", raw, got)
		}
	}
}
