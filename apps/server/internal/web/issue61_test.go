package web

import "testing"

func TestIssue61TrustedProxyTailscaleCGNAT(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"100.64.1.2:12345", true},
		{"100.64.0.1:443", true},
		{"100.127.255.254:8080", true},
		{"100.63.255.255:12345", false},
		{"100.128.0.1:12345", false},
		{"127.0.0.1:8080", true},
		{"10.0.0.1:8080", true},
		{"192.168.1.5:8080", true},
		{"8.8.8.8:12345", false},
		{"[fd7a:115c:a1e0::1]:8080", true},
	}
	for _, tc := range cases {
		if got := isTrustedProxyAddr(tc.addr); got != tc.want {
			t.Fatalf("isTrustedProxyAddr(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}
