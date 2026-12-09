package secrethost

import (
	"strings"
	"testing"
)

// A plain entry names its host and nothing under it; the destination's case,
// trailing dot and port take no part in the match.
func TestMatchAPlainEntryIsExact(t *testing.T) {
	for _, host := range []string{"example.org", "EXAMPLE.org", "example.org.", "example.org:443"} {
		if !Match("example.org", host) {
			t.Errorf("example.org does not match %q", host)
		}
	}
	for _, host := range []string{"api.example.org", "a.b.example.org", "example.org.evil", "aexample.org", "org", ""} {
		if Match("example.org", host) {
			t.Errorf("example.org matches %q", host)
		}
	}
	if !Match("[2001:db8::1]:443", "2001:db8::1") || !Match("192.0.2.1", "192.0.2.1:8443") {
		t.Error("an IP entry does not match its address")
	}
}

// `*.` opens exactly one label under the domain: never the apex, never a
// deeper name, never a host that merely ends with the domain's letters.
func TestMatchAOneLabelWildcard(t *testing.T) {
	if !Match("*.example.org", "a.example.org") || !Match("*.Example.org", "A.example.org.:443") {
		t.Error("*.example.org does not match a.example.org")
	}
	for _, host := range []string{"example.org", "a.b.example.org", "a.example.org.evil", "aexample.org", ".example.org"} {
		if Match("*.example.org", host) {
			t.Errorf("*.example.org matches %q", host)
		}
	}
}

// `**.` opens every depth under the domain, still never the apex.
func TestMatchAnyDepthWildcard(t *testing.T) {
	for _, host := range []string{"a.example.org", "a.b.example.org"} {
		if !Match("**.example.org", host) {
			t.Errorf("**.example.org does not match %q", host)
		}
	}
	for _, host := range []string{"example.org", "a.example.org.evil", "aexample.org", ".example.org", "a..example.org"} {
		if Match("**.example.org", host) {
			t.Errorf("**.example.org matches %q", host)
		}
	}
}

var invalidPatterns = []struct{ pattern, why string }{
	{"", "empty host"},
	{"*", "whole leading label"},
	{"**", "whole leading label"},
	{"*.", "needs a domain"},
	{"**.", "needs a domain"},
	{"*.com", "top-level domain"},
	{"**.org", "top-level domain"},
	{"a*.example.org", "whole leading label"},
	{"api.*.example.org", "whole leading label"},
	{"*.*.example.org", "whole leading label"},
	{"*.192.0.2.1", "not an IP address"},
	{"https://api.example.org", "not a bare host"},
	{"api.example.org/v1", "not a bare host"},
	{"api.example.org:443", "names a port"},
	{"example.org.", "empty label"},
	{"bad_label.example.org", "not a DNS label"},
	{"-bad.example.org", "not a DNS label"},
}

// Validate refuses every entry that is no host pattern, saying why and
// naming it.
func TestValidateRefusesWhatIsNoHostPattern(t *testing.T) {
	for _, tc := range invalidPatterns {
		err := Validate(tc.pattern)
		if err == nil {
			t.Errorf("Validate(%q) accepted it", tc.pattern)
			continue
		}
		if !strings.Contains(err.Error(), tc.why) {
			t.Errorf("Validate(%q) = %v, want it to say %q", tc.pattern, err, tc.why)
		}
	}
	for _, ok := range []string{"example.org", "API.example.org", "localhost", "*.example.org", "**.example.org", "*.co.uk", "192.0.2.1", "2001:db8::1"} {
		if err := Validate(ok); err != nil {
			t.Errorf("Validate(%q) = %v, want it accepted", ok, err)
		}
	}
	err := ValidateAll([]string{"example.org", "*.com"})
	if err == nil || !strings.Contains(err.Error(), "hosts[1]") || !strings.Contains(err.Error(), "*.com") {
		t.Errorf("ValidateAll = %v, want the second entry named by index and value", err)
	}
}

// An entry Validate refuses matches nothing, whatever host it seems to
// cover: a list written before the rule cannot open more than it says.
func TestMatchAnInvalidEntryMatchesNothing(t *testing.T) {
	for _, tc := range []struct{ pattern, host string }{
		{"*", "localhost"},
		{"**", "a.example.org"},
		{"*.com", "example.com"},
		{"**.org", "a.example.org"},
		{"api.*.example.org", "api.eu.example.org"},
		{"*.", "a."},
	} {
		if Match(tc.pattern, tc.host) {
			t.Errorf("the invalid entry %q matches %q", tc.pattern, tc.host)
		}
	}
}
