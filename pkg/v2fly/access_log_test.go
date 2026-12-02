package v2fly

import (
	"strings"
	"testing"
	"time"
)

func TestParseAccessLine(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*3600)
	tests := []struct {
		name   string
		line   string
		email  string
		domain string
		skip   AccessSkip
		millis int64
	}{
		{
			name:  "v5 line with from and detour",
			line:  "2026/12/02 21:56:00 from tcp:203.0.113.9:51234 accepted tcp:WWW.Example.COM.:443 [proxy] email: 1111@loxcloud.com",
			email: "1111@loxcloud.com", domain: "www.example.com", millis: time.Date(2026, 12, 2, 21, 56, 0, 0, zone).UnixMilli(),
		},
		{
			name:  "vless suffix is preserved",
			line:  "2026/12/02 21:56:01.250000 203.0.113.9:51234 accepted udp:cdn.example.net:443 [vless -> direct] email: 2222@loxcloud.com#vless",
			email: "2222@loxcloud.com#vless", domain: "cdn.example.net", millis: time.Date(2026, 12, 2, 21, 56, 1, 250_000_000, zone).UnixMilli(),
		},
		{
			name:  "destination without port",
			line:  "2026/12/02 21:56:02 from 203.0.113.9:1 accepted tcp:example.org email: a@b",
			email: "a@b", domain: "example.org", millis: time.Date(2026, 12, 2, 21, 56, 2, 0, zone).UnixMilli(),
		},
		{name: "ipv4 destination", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:93.184.216.34:443 [proxy] email: a@b", skip: AccessSkipIP},
		{name: "ipv6 destination", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:[2001:db8::1]:443 [proxy] email: a@b", skip: AccessSkipIP},
		{name: "no email", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:example.org:443 [proxy]", skip: AccessSkipNoEmail},
		{name: "rejected", line: "2026/12/02 21:56:03 from 1.1.1.1:1 rejected tcp:example.org:443", skip: AccessSkipRejected},
		{name: "invalid ipv4 is not a domain", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:256.1.1.1:443 email: a@b", skip: AccessSkipDomain},
		{name: "five dotted numbers", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:1.2.3.4.5:443 email: a@b", skip: AccessSkipDomain},
		{name: "numeric top-level label", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:foo.123:443 email: a@b", skip: AccessSkipDomain},
		{name: "single numeric label", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:12345:443 email: a@b", skip: AccessSkipDomain},
		{name: "unicode host", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:例え.jp:443 email: a@b", skip: AccessSkipDomain},
		{name: "unix destination", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted unix:/run/x.sock email: a@b", skip: AccessSkipNonTCPUDP},
		{name: "garbage", line: "[Info] app/dispatcher: sniffing", skip: AccessSkipMalformed},
		{name: "bad calendar date", line: "2026/13/45 21:56:03 from 1.1.1.1:1 accepted tcp:example.org:443 email: a@b", skip: AccessSkipTime},
		{
			// A client-chosen hostname with spaces must not smuggle an identity into the line.
			name: "hostname with spaces",
			line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:evil.com email: victim@loxcloud.com:443 [proxy] email: attacker@loxcloud.com",
			skip: AccessSkipMalformed,
		},
		{name: "foreign hash in identity", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:example.org:443 email: a#b@x", skip: AccessSkipMalformed},
		{name: "vless suffix any case", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:example.org:443 email: A@x#VLESS", email: "A@x#VLESS", domain: "example.org", millis: time.Date(2026, 12, 2, 21, 56, 3, 0, zone).UnixMilli()},
		{name: "before the server's earliest time", line: "2019/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:example.org:443 email: a@b", skip: AccessSkipTime},
		{name: "overlong", line: "2026/12/02 21:56:03 from 1.1.1.1:1 accepted tcp:" + strings.Repeat("a", 5000) + ":443 email: a@b", skip: AccessSkipMalformed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			event, skip := ParseAccessLine(test.line+"\r\n", zone)
			if skip != test.skip {
				t.Fatalf("skip = %q, want %q", skip, test.skip)
			}
			if skip != AccessOK {
				return
			}
			if event.Email != test.email || event.Domain != test.domain || event.AcceptedAt.UnixMilli() != test.millis {
				t.Fatalf("event = %+v (ms %d), want %s %s %d", event, event.AcceptedAt.UnixMilli(), test.email, test.domain, test.millis)
			}
		})
	}
}

func TestNormalizeAccessDomain(t *testing.T) {
	for host, want := range map[string]string{"Example.COM": "example.com", "a.b-c.d_e.": "a.b-c.d_e", "localhost": "localhost", "123.example.com": "123.example.com", "foo.co1": "foo.co1", "a.b2": "a.b2"} {
		if got, ok := NormalizeAccessDomain(host); !ok || got != want {
			t.Errorf("%q = %q, %v; want %q", host, got, ok, want)
		}
	}
	for _, host := range []string{"", ".", "a..b", "1.2.3.4", "::1", "-", "-a.com", "a-.com", "a b", "é.com", "256.1.1.1", "1.2.3.4.5", "foo.123", "foo.123.", "123", "1e3.4", strings.Repeat("a", 64) + ".com", strings.Repeat("a.", 130)} {
		if got, ok := NormalizeAccessDomain(host); ok {
			t.Errorf("%q accepted as %q", host, got)
		}
	}
}
