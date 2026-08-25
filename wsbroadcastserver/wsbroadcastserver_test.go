// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package wsbroadcastserver

import (
	"testing"
)

func TestParseClientIPHeader(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string // "" means expect an error
	}{
		{"93.184.216.34", "93.184.216.34"},           // CF-Connecting-IP style single value
		{"2606:4700::1111", "2606:4700::1111"},       // IPv6
		{"10.0.0.1, 93.184.216.34", "93.184.216.34"}, // XFF: client-claimed entry ignored, last (proxy-written) entry wins
		{" 93.184.216.34 ", "93.184.216.34"},         // whitespace tolerated
		{"93.184.216.34, 10.0.0.1", ""},              // spoof: private IP in the trusted position
		{"127.0.0.1", ""},                            // loopback
		{"0.0.0.0", ""},                              // unspecified
		{"fe80::1", ""},                              // link-local
		{"fc00::1", ""},                              // IPv6 ULA
		{"not-an-ip", ""},                            // garbage
		{"", ""},                                     // empty value
	} {
		ip, err := parseClientIPHeader(tc.value)
		if tc.want == "" {
			Expect(t, err != nil, "expected error for header value", tc.value)
		} else {
			Require(t, err, "unexpected error for header value", tc.value)
			Expect(t, ip.String() == tc.want, "for header value", tc.value, "got", ip.String(), "want", tc.want)
		}
	}
}
