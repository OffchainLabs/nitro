// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package wsbroadcastserver

import (
	"log/slog"
	"testing"

	"github.com/offchainlabs/nitro/util/testhelpers"
)

func TestParseClientIPHeader(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string // "" means expect an error
	}{
		{"93.184.216.34", "93.184.216.34"},                 // CF-Connecting-IP style single value
		{"2606:4700::1111", "2606:4700::1111"},             // IPv6
		{"10.0.0.1, 93.184.216.34", "93.184.216.34"},       // XFF: client-claimed entry ignored, last (proxy-written) entry wins
		{" 93.184.216.34 ", "93.184.216.34"},               // whitespace tolerated
		{"93.184.216.34:56789", "93.184.216.34"},           // ip:port (e.g. Azure Application Gateway XFF style)
		{"[2606:4700::1111]:443", "2606:4700::1111"},       // bracketed IPv6 with port
		{"10.0.0.1, 93.184.216.34:56789", "93.184.216.34"}, // XFF with ip:port in the trusted position
		{"93.184.216.34, 10.0.0.1", ""},                    // spoof: private IP in the trusted position
		{"10.0.0.1:56789", ""},                             // private IP not laundered by its port suffix
		{"127.0.0.1", ""},                                  // loopback
		{"0.0.0.0", ""},                                    // unspecified
		{"fe80::1", ""},                                    // link-local
		{"fc00::1", ""},                                    // IPv6 ULA
		{"not-an-ip", ""},                                  // garbage
		{"", ""},                                           // empty value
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

func TestBroadcasterConfigValidateClientIP(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     string
		fromSocket bool
		wantErr    bool
	}{
		{name: "default", header: "", fromSocket: false, wantErr: false},
		{name: "custom header", header: "X-Forwarded-For", fromSocket: false, wantErr: false},
		{name: "from socket", header: "", fromSocket: true, wantErr: false},
		{name: "mutually exclusive", header: "X-Forwarded-For", fromSocket: true, wantErr: true},
		{name: "invalid header name", header: "not a header", fromSocket: false, wantErr: true},
	} {
		config := DefaultBroadcasterConfig
		config.ClientIPHeader = tc.header
		config.ClientIPFromSocket = tc.fromSocket
		err := config.Validate()
		if tc.wantErr {
			Expect(t, err != nil, "expected Validate error for", tc.name)
		} else {
			Require(t, err, "unexpected Validate error for", tc.name)
		}
	}
}

func TestBroadcasterConfigValidateDeprecatedCatchup(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelWarn)
	for _, tc := range []struct {
		name          string
		limitCatchup  bool
		maxCatchup    int
		wantLimitWarn bool
		wantMaxWarn   bool
	}{
		{name: "defaults", limitCatchup: false, maxCatchup: -1},
		{name: "limit-catchup set", limitCatchup: true, maxCatchup: -1, wantLimitWarn: true},
		{name: "max-catchup set", limitCatchup: false, maxCatchup: 100, wantMaxWarn: true},
		{name: "both set", limitCatchup: true, maxCatchup: 0, wantLimitWarn: true, wantMaxWarn: true},
	} {
		logHandler.Clear()
		config := DefaultBroadcasterConfig
		config.LimitCatchup = tc.limitCatchup
		config.MaxCatchup = tc.maxCatchup
		Require(t, config.Validate(), "unexpected Validate error for", tc.name)
		gotLimitWarn := logHandler.WasLoggedAtLevel("limit-catchup is deprecated", slog.LevelWarn)
		gotMaxWarn := logHandler.WasLoggedAtLevel("max-catchup is deprecated", slog.LevelWarn)
		Expect(t, gotLimitWarn == tc.wantLimitWarn, tc.name, "limit-catchup warning: got", gotLimitWarn, "want", tc.wantLimitWarn)
		Expect(t, gotMaxWarn == tc.wantMaxWarn, tc.name, "max-catchup warning: got", gotMaxWarn, "want", tc.wantMaxWarn)
	}
}
