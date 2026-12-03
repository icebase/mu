package accessreceiver

import (
	"testing"
	"time"
)

func TestNormalizeDomain(t *testing.T) {
	tests := []struct {
		in, domain, root string
		ok               bool
	}{
		{"WWW.Google.COM.", "www.google.com", "google.com", true},
		{"cdn.example.co.uk", "cdn.example.co.uk", "example.co.uk", true},
		{"a.b.github.io", "a.b.github.io", "b.github.io", true},
		{"github.io", "github.io", "github.io", true}, // a public suffix is its own root
		{"localhost", "localhost", "localhost", true}, // single label
		{"1.2.3.999", "", "", false},                  // numeric TLD
		{"8.8.8.8", "", "", false},
		{"::1", "", "", false},
		{"host:443", "", "", false},
		{"bad..name", "", "", false},
		{"-bad.example.com", "", "", false},
		{"", "", "", false},
	}
	for _, tt := range tests {
		d, r, err := NormalizeDomain(tt.in)
		if (err == nil) != tt.ok || d != tt.domain || r != tt.root {
			t.Errorf("NormalizeDomain(%q) = %q, %q, %v", tt.in, d, r, err)
		}
	}
}

func TestNormalizeAccount(t *testing.T) {
	for in, want := range map[string]string{
		"U1@LoxCloud.com#vless": "u1@loxcloud.com",
		"u1@loxcloud.com":       "u1@loxcloud.com",
		" u1@x.com#vmess#x ":    "u1@x.com",
		"#vless":                "",
		"":                      "",
	} {
		if got := NormalizeAccount(in); got != want {
			t.Errorf("NormalizeAccount(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseAccessLine(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	ok, reason := ParseAccessLine(
		"2026/12/03 00:00:10.123456 from tcp:1.2.3.4:5555 accepted tcp:WWW.Google.com.:443 [in -> direct] email: U1@LoxCloud.com#vless", loc)
	if reason != "" {
		t.Fatalf("unexpected skip %q", reason)
	}
	want := ParsedAccess{
		BackendEmail: "U1@LoxCloud.com#vless",
		Account:      "u1@loxcloud.com",
		Domain:       "www.google.com",
		RootDomain:   "google.com",
		EventTime:    time.Date(2026, 12, 2, 16, 0, 10, 123456000, time.UTC),
	}
	if ok != want {
		t.Fatalf("got %+v, want %+v", ok, want)
	}

	skips := map[string]string{
		// Bare source endpoint (no "from" prefix) follows the same rules.
		"2026/12/03 12:40:00 192.0.2.10:45678 accepted tcp:8.8.8.8:53 email: u@x.com":                      SkipIPDestination,
		"2026/12/03 12:40:00 [2001:db8::10]:45678 accepted tcp:8.8.8.8:53 email: u@x.com":                  SkipIPDestination,
		"2026/12/03 12:40:00 192.0.2.10:45678 accepted tcp:example.org:80":                                 SkipNoAccount,
		"2026/12/03 12:40:00 192.0.2.10:45678 accepted tcp:example.org:80 email: #vless":                   SkipNoAccount,
		"2026/12/03 12:40:00 192.0.2.10:45678 accepted tcp:bad_$host.com:80 email: u@x.com":                SkipInvalidDomain,
		"2026/12/03 12:40:00 192.0.2.10:45678 accepted tcp:nohostport email: u@x.com":                      SkipMalformed,
		"2026/12/03 12:40:00 192.0.2.10:45678 rejected proxy/vmess: invalid user":                          SkipRejected,
		"2026/12/03 12:40:00 not-an-endpoint accepted tcp:example.org:80 email: u@x.com":                   SkipMalformed,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 accepted tcp:8.8.8.8:53 [in -> out] email: u@x.com":        SkipIPDestination,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 accepted tcp:[2001:db8::1]:443 [in -> out] email: u@x.com": SkipIPDestination,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 accepted tcp:example.org:80 [in -> out]":                   SkipNoAccount,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 accepted tcp:example.org:80 [in -> out] email: #vless":     SkipNoAccount,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 rejected  proxy/vmess/encoding: invalid user":              SkipRejected,
		"2026/12/03 00:00:12 rejected proxy/vmess: bad":                                                    SkipRejected,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 accepted tcp:1.2.3.999:80 [in -> out] email: u@x.com":      SkipInvalidDomain,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 accepted tcp:bad_$host.com:80 [in -> out] email: u@x.com":  SkipInvalidDomain,
		"2026/12/03 00:00:12 from tcp:1.2.3.4:5 accepted tcp:nohostport [in -> out] email: u@x.com":        SkipMalformed,
		"2026/13/45 00:00:12 from tcp:1.2.3.4:5 accepted tcp:example.org:80 [in -> out] email: u@x.com":    SkipMalformed,
		"[Info] core: V2Ray 5.0 started": SkipMalformed,
		"":                               SkipMalformed,
	}
	for line, want := range skips {
		if _, got := ParseAccessLine(line, loc); got != want {
			t.Errorf("ParseAccessLine(%q) skip = %q, want %q", line, got, want)
		}
	}
}

func TestParseAccessLineSourceForms(t *testing.T) {
	loc := time.UTC
	// Synthetic lines; the bare-endpoint forms have no "from" prefix.
	lines := []string{
		"2026/12/03 12:40:00.123456 192.0.2.10:45678 accepted tcp:example.net:443 email: smoke@example.net#vless",
		"2026/12/03 12:40:00.123456 [2001:db8::10]:45678 accepted tcp:example.net:443 email: smoke@example.net#vless",
		"2026/12/03 12:40:00.123456 tcp:192.0.2.10:45678 accepted tcp:example.net:443 [in -> out] email: smoke@example.net#vless",
		"2026/12/03 12:40:00.123456 from 192.0.2.10:45678 accepted tcp:example.net:443 email: smoke@example.net#vless",
		"2026/12/03 12:40:00.123456 from tcp:[2001:db8::10]:45678 accepted tcp:example.net:443 email: smoke@example.net#vless",
		"2026/12/03 12:40:00.123456 accepted tcp:example.net:443 email: smoke@example.net#vless", // source omitted
	}
	want := ParsedAccess{
		BackendEmail: "smoke@example.net#vless",
		Account:      "smoke@example.net",
		Domain:       "example.net",
		RootDomain:   "example.net",
		EventTime:    time.Date(2026, 12, 3, 12, 40, 0, 123456000, time.UTC),
	}
	for _, line := range lines {
		got, reason := ParseAccessLine(line, loc)
		if reason != "" || got != want {
			t.Errorf("ParseAccessLine(%q) = %+v, %q; want %+v", line, got, reason, want)
		}
	}
}

func TestBatchHashCanonical(t *testing.T) {
	entries := []Entry{{TimeNano: 1, Line: "a"}, {TimeNano: 2, Line: "b"}}
	a := Batch{Streams: []Stream{NewStream(map[string]string{"node_id": "n", "service": "v2ray"}, entries)}}
	b := Batch{Streams: []Stream{NewStream(map[string]string{"service": "v2ray", "node_id": "n"}, entries)}}
	if a.Hash() != b.Hash() {
		t.Error("label order must not change the hash")
	}
	swapped := Batch{Streams: []Stream{NewStream(map[string]string{"node_id": "n", "service": "v2ray"},
		[]Entry{entries[1], entries[0]})}}
	if a.Hash() == swapped.Hash() {
		t.Error("entry order must change the hash")
	}
	dup := Batch{Streams: []Stream{NewStream(map[string]string{"node_id": "n", "service": "v2ray"},
		append(append([]Entry{}, entries...), entries[1]))}}
	if a.Hash() == dup.Hash() {
		t.Error("a duplicated entry must change the hash")
	}
	// Length prefixes keep different splits of the same bytes apart.
	x := Batch{Streams: []Stream{NewStream(map[string]string{"a": "bc"}, nil)}}
	y := Batch{Streams: []Stream{NewStream(map[string]string{"ab": "c"}, nil)}}
	if x.Hash() == y.Hash() {
		t.Error("label key/value boundary must be part of the hash")
	}
}
