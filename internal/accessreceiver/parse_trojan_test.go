package accessreceiver

import (
	"context"
	"fmt"
	"testing"
	"time"
)

const (
	trojanHashA = "0123456789abcdef0123456789abcdef0123456789abcdef01234567"
	trojanHashB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba98"
)

func trojanTextLine(hash, target string) string {
	return fmt.Sprintf("[INFO]  2026/12/11 15:51:27 user %s from 203.0.113.9:51234 tunneling to %s closed sent: 44.07 KiB recv: 107.81 KiB", hash, target)
}

func trojanSlogLine(hash, target string) string {
	return fmt.Sprintf(`time=2026-12-11T15:47:04.393Z level=INFO msg="user connection closed" user=%s remote=203.0.113.9:51234 target=%s sent="127 B" recv="86 B"`, hash, target)
}

func TestParseTrojanLine(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	account := "trojan:" + trojanHashA

	ok := map[string]ParsedAccess{
		// Legacy text format: zone-less time in the configured zone -> UTC.
		trojanTextLine(trojanHashA, "WWW.Google.com.:443"): {
			BackendEmail: account, Account: account, Domain: "www.google.com", RootDomain: "google.com",
			EventTime: time.Date(2026, 12, 11, 7, 51, 27, 0, time.UTC),
		},
		trojanTextLine(trojanHashA, "cdn.example.co.uk:8443"): {
			BackendEmail: account, Account: account, Domain: "cdn.example.co.uk", RootDomain: "example.co.uk",
			EventTime: time.Date(2026, 12, 11, 7, 51, 27, 0, time.UTC),
		},
		// slog format: RFC 3339 -> UTC, quoted counters, upper-case hash is lower-cased.
		trojanSlogLine(trojanHashA, "api.example.com:443"): {
			BackendEmail: account, Account: account, Domain: "api.example.com", RootDomain: "example.com",
			EventTime: time.Date(2026, 12, 11, 15, 47, 4, 393000000, time.UTC),
		},
		trojanSlogLine("0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF01234567", "api.example.com:443"): {
			BackendEmail: account, Account: account, Domain: "api.example.com", RootDomain: "example.com",
			EventTime: time.Date(2026, 12, 11, 15, 47, 4, 393000000, time.UTC),
		},
		// An offset in the slog time is honoured and converted to UTC.
		`time=2026-12-11T23:47:04+08:00 level=INFO msg="user connection closed" user=` + trojanHashA + ` remote=1.2.3.4:5 target=a.example.com:80`: {
			BackendEmail: account, Account: account, Domain: "a.example.com", RootDomain: "example.com",
			EventTime: time.Date(2026, 12, 11, 15, 47, 4, 0, time.UTC),
		},
		// Surrounding whitespace and an unquoted counter are tolerated.
		"  " + trojanSlogLine(trojanHashA, "a.example.com:80") + "  ": {
			BackendEmail: account, Account: account, Domain: "a.example.com", RootDomain: "example.com",
			EventTime: time.Date(2026, 12, 11, 15, 47, 4, 393000000, time.UTC),
		},
	}
	for line, want := range ok {
		got, reason := ParseTrojanLine(line, loc)
		if reason != "" || got != want {
			t.Errorf("ParseTrojanLine(%q) = %+v, %q; want %+v", line, got, reason, want)
		}
	}

	skips := map[string]string{
		// IP destinations and invalid domains.
		trojanTextLine(trojanHashA, "8.8.8.8:53"):            SkipIPDestination,
		trojanSlogLine(trojanHashA, "8.8.8.8:53"):            SkipIPDestination,
		trojanSlogLine(trojanHashA, "[2001:db8::1]:443"):     SkipIPDestination,
		trojanTextLine(trojanHashA, "1.2.3.999:80"):          SkipInvalidDomain,
		trojanSlogLine(trojanHashA, "bad_$host.example:443"): SkipInvalidDomain,
		trojanSlogLine(trojanHashA, "nohostport"):            SkipMalformed,
		trojanTextLine(trojanHashA, "nohostport"):            SkipMalformed,
		trojanSlogLine(trojanHashA, `""`):                    SkipMalformed,
		// Invalid user hashes.
		trojanTextLine("abc", "example.com:443"):                                                                    SkipInvalidUser,
		trojanSlogLine(trojanHashA+"0", "example.com:443"):                                                          SkipInvalidUser, // 57 chars
		trojanSlogLine(trojanHashA[:55], "example.com:443"):                                                         SkipInvalidUser, // 55 chars
		trojanSlogLine("zz"+trojanHashA[2:], "example.com:443"):                                                     SkipInvalidUser, // not hex
		trojanSlogLine("trojan:"+trojanHashA, "example.com:443"):                                                    SkipInvalidUser,
		`time=2026-12-11T15:47:04Z level=INFO msg="user connection closed" remote=1.2.3.4:5 target=example.com:443`: SkipInvalidUser,
		// Bad timestamps.
		`time=yesterday level=INFO msg="user connection closed" user=` + trojanHashA + ` target=example.com:443`:  SkipMalformed,
		"[INFO]  2026/13/45 15:51:27 user " + trojanHashA + " from 1.2.3.4:5 tunneling to example.com:443 closed": SkipMalformed,
		// Noise lines are ignored, in both formats.
		`time=2026-12-11T15:47:04.393Z level=INFO msg="tcp connection accepted" remote=1.2.3.4:5`:                SkipIgnored,
		`time=2026-12-11T15:47:04.393Z level=INFO msg="tls connection accepted" remote=1.2.3.4:5`:                SkipIgnored,
		`time=2026-12-11T15:47:04.393Z level=WARN msg="tls handshake failed" remote=1.2.3.4:5 err="EOF"`:         SkipIgnored,
		`time=2026-12-11T15:47:04.393Z level=WARN msg="connection with invalid trojan header" remote=1.2.3.4:5`:  SkipIgnored,
		`time=2026-12-11T15:47:04.393Z level=INFO msg="redirecting connection" remote=1.2.3.4:5 to=127.0.0.1:80`: SkipIgnored,
		`time=2026-12-11T15:47:04.393Z level=INFO msg="redirection done"`:                                        SkipIgnored,
		"[INFO]  2026/12/11 15:51:27 tls handshake failed from 1.2.3.4:5":                                        SkipIgnored,
		"[INFO]  2026/12/11 15:51:27 redirecting connection from 1.2.3.4:5":                                      SkipIgnored,
		"[WARN]  2026/12/11 15:51:27 user " + trojanHashA + " from 1.2.3.4:5 tunneling to example.com:443":       SkipIgnored, // no "closed"
		// Things that are not Trojan logs at all.
		"2026/12/03 00:00:10 from tcp:1.2.3.4:5555 accepted tcp:www.google.com:443 email: u@x.com": SkipMalformed,
		`time=2026-12-11T15:47:04Z msg="user connection closed" user="unterminated`:                SkipMalformed,
		`time=2026-12-11T15:47:04Z msg=no-level`:                                                   SkipMalformed,
		"hello world":                                                                              SkipMalformed,
		"":                                                                                         SkipMalformed,
	}
	for line, want := range skips {
		if _, got := ParseTrojanLine(line, loc); got != want {
			t.Errorf("ParseTrojanLine(%q) skip = %q, want %q", line, got, want)
		}
	}
}

func TestParseLogfmt(t *testing.T) {
	kv, ok := parseLogfmt(`time=2026-12-11T15:47:04.393Z level=INFO msg="user \"x\" closed" empty="" sent="127 B"`)
	if !ok || kv["msg"] != `user "x" closed` || kv["empty"] != "" || kv["sent"] != "127 B" || kv["level"] != "INFO" {
		t.Fatalf("kv = %v, %v", kv, ok)
	}
	for _, bad := range []string{`novalue`, `=x`, `a="open`, `a b=c`} {
		if _, ok := parseLogfmt(bad); ok {
			t.Errorf("parseLogfmt(%q) should fail", bad)
		}
	}
}

func TestIsTrojanStream(t *testing.T) {
	for labels, want := range map[string]bool{
		"trojan":   true,
		"trajon":   true,
		" Trojan ": true,
		"TRAJON":   true,
		"v2ray":    false,
		"":         false,
		"trojan-x": false,
	} {
		s := NewStream(map[string]string{TrojanServiceLabel: labels}, nil)
		if got := IsTrojanStream(s); got != want {
			t.Errorf("IsTrojanStream(%q) = %v, want %v", labels, got, want)
		}
	}
	if IsTrojanStream(NewStream(map[string]string{"service": "v2ray"}, nil)) {
		t.Error("a stream without compose_service must use the V2Fly parser")
	}
}

func TestParseStreamLineDispatch(t *testing.T) {
	trojanLine := trojanSlogLine(trojanHashA, "example.com:443")
	v2Line := "2026/12/03 00:00:10 from tcp:1.2.3.4:5555 accepted tcp:www.google.com:443 [in -> direct] email: u1@loxcloud.com"

	for _, svc := range []string{"trojan", "trajon"} {
		s := NewStream(map[string]string{TrojanServiceLabel: svc}, nil)
		if p, reason := ParseStreamLine(s, trojanLine, time.UTC); reason != "" || p.Account != "trojan:"+trojanHashA {
			t.Errorf("%s: %+v, %q", svc, p, reason)
		}
		// A V2Fly line on a Trojan stream is not an access record.
		if _, reason := ParseStreamLine(s, v2Line, time.UTC); reason != SkipMalformed {
			t.Errorf("%s: v2fly line reason = %q", svc, reason)
		}
	}
	for _, labels := range []map[string]string{
		{"service": "v2ray"},
		{TrojanServiceLabel: "v2ray"},
		{TrojanServiceLabel: "xray"},
	} {
		s := NewStream(labels, nil)
		if p, reason := ParseStreamLine(s, v2Line, time.UTC); reason != "" || p.Account != "u1@loxcloud.com" {
			t.Errorf("%v: %+v, %q", labels, p, reason)
		}
		if _, reason := ParseStreamLine(s, trojanLine, time.UTC); reason != SkipMalformed {
			t.Errorf("%v: trojan line reason = %q", labels, reason)
		}
	}
}

// mixedBatch combines a V2Fly stream and Trojan streams of both spellings.
func mixedBatch() Batch {
	return Batch{Streams: []Stream{
		NewStream(map[string]string{"node_id": "hk-1", "service": "v2ray"}, []Entry{
			{TimeNano: 1796200000000000001, Line: "2026/12/03 00:00:10 from tcp:1.2.3.4:5555 accepted tcp:www.google.com:443 [in -> direct] email: u1@loxcloud.com#vless"},
		}),
		NewStream(map[string]string{"node_id": "hk-1", "type": "mu", "source": "stdout", TrojanServiceLabel: "trojan"}, []Entry{
			{TimeNano: 1796200000000000002, Line: trojanTextLine(trojanHashA, "www.google.com:443")},
			{TimeNano: 1796200000000000003, Line: `time=2026-12-11T15:47:03Z level=INFO msg="tcp connection accepted" remote=1.2.3.4:5`},
			{TimeNano: 1796200000000000004, Line: trojanSlogLine(trojanHashA, "8.8.8.8:53")},
			{TimeNano: 1796200000000000005, Line: trojanSlogLine("deadbeef", "example.com:443")},
			{TimeNano: 1796200000000000006, Line: trojanSlogLine(trojanHashA, "api.example.com:443")},
		}),
		NewStream(map[string]string{"node_id": "us-1", "type": "mu", "source": "stdout", TrojanServiceLabel: "trajon"}, []Entry{
			{TimeNano: 1796200000000000007, Line: trojanSlogLine(trojanHashB, "cdn.example.co.uk:443")},
		}),
	}}
}

func TestIngestMixedV2FlyAndTrojanIsIdempotent(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, nil)
	batch := mixedBatch()

	res, err := in.Ingest(context.Background(), "mix-1", batch)
	if err != nil {
		t.Fatal(err)
	}
	if res.Duplicate || res.Accepted != 4 {
		t.Fatalf("result = %+v", res)
	}
	wantSkipped := map[string]uint64{SkipIgnored: 1, SkipIPDestination: 1, SkipInvalidUser: 1}
	if fmt.Sprint(res.Skipped) != fmt.Sprint(wantSkipped) {
		t.Fatalf("skipped = %v, want %v", res.Skipped, wantSkipped)
	}
	want := []string{
		"hk-1|trojan:" + trojanHashA + "|api.example.com|example.com",
		"hk-1|trojan:" + trojanHashA + "|www.google.com|google.com",
		"hk-1|u1@loxcloud.com|www.google.com|google.com",
		"us-1|trojan:" + trojanHashB + "|cdn.example.co.uk|example.co.uk",
	}
	if got := store.sortedEventKeys(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
	for _, e := range store.events {
		if e.Account[:7] == "trojan:" && e.BackendEmail != e.Account {
			t.Errorf("trojan backend_email = %q, want %q", e.BackendEmail, e.Account)
		}
	}

	// Event numbering is the flat entry index across streams.
	seqs := map[uint32]bool{}
	for _, e := range store.events {
		seqs[e.EventSeq] = true
	}
	for _, seq := range []uint32{0, 1, 5, 6} {
		if !seqs[seq] {
			t.Errorf("missing event_seq %d in %v", seq, seqs)
		}
	}

	// Replaying the same delivery id acknowledges without writing again.
	res, err = in.Ingest(context.Background(), "mix-1", batch)
	if err != nil || !res.Duplicate {
		t.Fatalf("replay = %+v, %v", res, err)
	}
	if store.physical() != 4 || store.distinct() != 4 {
		t.Fatalf("physical = %d, distinct = %d, want 4", store.physical(), store.distinct())
	}
}
