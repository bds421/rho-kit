package clientip

import "testing"

func TestKeyCountsAnIPv6ClientByIts64(t *testing.T) {
	for ip, want := range map[string]string{
		"192.0.2.7":                 "192.0.2.7",
		"::ffff:192.0.2.7":          "192.0.2.7",
		"2001:db8:1:2::1":           "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::9":      "2001:db8:1:2::/64",
		"2001:db8:1:3::1":           "2001:db8:1:3::/64",
		"fe80::1%eth0":              "fe80::/64",
		"":                          "",
		"not an address":            "",
		"192.0.2.7:443":             "",
		"[2001:db8:1:2::1]:443":     "",
		"2001:db8:1:2::1/64":        "",
		"::1":                       "::/64",
		"2001:db8:ffff:ffff::":      "2001:db8:ffff:ffff::/64",
		"2001:0db8:0001:0002::0001": "2001:db8:1:2::/64",
	} {
		if got := Key(ip); got != want {
			t.Errorf("Key(%q) = %q, want %q", ip, got, want)
		}
	}
}

func TestPrefixTakesTheGivenLength(t *testing.T) {
	if got := Prefix("2001:db8:1:2::1", 128); got != "2001:db8:1:2::1/128" {
		t.Errorf("Prefix(/128) = %q", got)
	}
	if got := Prefix("2001:db8:1:2::1", 48); got != "2001:db8:1::/48" {
		t.Errorf("Prefix(/48) = %q", got)
	}
	if got := Prefix("192.0.2.7", 48); got != "192.0.2.7" {
		t.Errorf("Prefix of IPv4 = %q", got)
	}
}

func TestPrefixRefusesAnOutOfRangeLength(t *testing.T) {
	for _, bits := range []int{0, -1, 129} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Prefix(%d) did not panic", bits)
				}
			}()
			Prefix("2001:db8::1", bits)
		}()
	}
}
