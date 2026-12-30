package httpdial

import (
	"net"
	"testing"
)

// Where a cloud serves its metadata is refused to a caller that may reach private
// hosts, and nothing else of those is.
func TestIsMetadata(t *testing.T) {
	for addr, want := range map[string]bool{
		"169.254.169.254": true, "169.254.170.2": true, "169.254.42.42": true, "100.100.100.200": true, "192.0.0.192": true, "168.63.129.16": true,
		"::ffff:169.254.169.254": true, "64:ff9b::a9fe:a9fe": true, "2002:a9fe:a9fe::1": true, "64:ff9b::c000:c0": true, "fe80::1": true,
		"fd00:ec2::254": true, "fd00:ec2::23": true, "fd20:ce::254": true, "fd00:c1::a9fe:a9fe": true, "fd00:42::42": true, "fd00:a9fe:a9fe::1": true,
		"10.0.0.5": false, "192.168.1.10": false, "100.64.0.1": false, "127.0.0.1": false, "::1": false, "fd00::1": false, "fd00:42::43": false, "64:ff9b::a00:5": false,
		"8.8.8.8": false, "2001:4860:4860::8888": false,
	} {
		ip := net.ParseIP(addr)
		if got := IsMetadata(ip); got != want {
			t.Errorf("IsMetadata(%s) = %v", addr, got)
		}
		if want && IsPublicUnicast(ip) {
			t.Errorf("%s is public", addr)
		}
	}
}
