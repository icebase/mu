package accessreceiver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus"

	accessv1 "github.com/icebase/mu/proto/access/v1"
)

const fixtureEvents = 6

func newTestIngestor(t *testing.T, store Store, mutate func(*Config)) *Ingestor {
	t.Helper()
	cfg := testConfig(t, mutate)
	return NewIngestor(store, cfg.Access, cfg.LogLocation(), NewMetrics(prometheus.NewRegistry()))
}

func TestIngestFixture(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, nil)

	res, err := in.Ingest(context.Background(), "d1", fixtureBatch(t))
	if err != nil {
		t.Fatal(err)
	}
	if res.Duplicate || res.Accepted != fixtureEvents {
		t.Fatalf("result = %+v", res)
	}
	wantSkipped := map[string]uint64{
		SkipIPDestination: 1, SkipNoAccount: 1, SkipRejected: 1, SkipMalformed: 1, SkipInvalidDomain: 1,
	}
	if len(res.Skipped) != len(wantSkipped) {
		t.Fatalf("skipped = %v", res.Skipped)
	}
	for k, v := range wantSkipped {
		if res.Skipped[k] != v {
			t.Errorf("skipped[%s] = %d, want %d", k, res.Skipped[k], v)
		}
	}

	want := []string{
		"hk-1|u1@loxcloud.com|www.google.com|google.com", // both the VMess and the '#vless' lines merge into one account
		"hk-1|u1@loxcloud.com|www.google.com|google.com",
		"hk-1|u2@loxcloud.com|cdn.example.co.uk|example.co.uk", // an identical repeated line is kept
		"hk-1|u2@loxcloud.com|cdn.example.co.uk|example.co.uk",
		"us-1|u1@loxcloud.com|a.b.github.io|b.github.io",
		"us-1|u3@loxcloud.com|api.example.com|example.com",
	}
	got := store.sortedEventKeys()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
	// Event numbering is the flat entry index and the Loki time is kept.
	first := store.events[0]
	if first.EventSeq != 0 || first.DeliveryID != "d1" || first.LokiTime.UnixNano() != 1796200000000000001 {
		t.Errorf("first event = %+v", first)
	}
	if first.BackendEmail != "u1@loxcloud.com" || store.events[1].BackendEmail != "U1@LoxCloud.com#vless" {
		t.Errorf("backend_email must keep the raw identifier: %q, %q", first.BackendEmail, store.events[1].BackendEmail)
	}
}

func TestIngestDuplicateIsCountedOnce(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, nil)
	batch := fixtureBatch(t)

	if _, err := in.Ingest(context.Background(), "d1", batch); err != nil {
		t.Fatal(err)
	}
	res, err := in.Ingest(context.Background(), "d1", batch)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Duplicate || res.Accepted != fixtureEvents {
		t.Fatalf("replay result = %+v", res)
	}
	if store.physical() != fixtureEvents {
		t.Fatalf("physical rows = %d, want %d", store.physical(), fixtureEvents)
	}
}

func TestIngestSameIDDifferentPayload(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, nil)
	batch := fixtureBatch(t)
	if _, err := in.Ingest(context.Background(), "d1", batch); err != nil {
		t.Fatal(err)
	}

	reordered := fixtureBatch(t)
	e := reordered.Streams[0].Entries
	e[0], e[1] = e[1], e[0]
	_, err := in.Ingest(context.Background(), "d1", reordered)
	requireCode(t, err, connect.CodeAlreadyExists)

	trimmed := fixtureBatch(t)
	trimmed.Streams = trimmed.Streams[:1]
	_, err = in.Ingest(context.Background(), "d1", trimmed)
	requireCode(t, err, connect.CodeAlreadyExists)
	if store.physical() != fixtureEvents {
		t.Fatalf("a conflicting delivery must not write: %d rows", store.physical())
	}
}

// A pending record (crash before the events were stored) also pins the payload.
func TestIngestPendingPinsPayload(t *testing.T) {
	store := newMemStore()
	store.fail["insert"] = failure{nth: 1}
	in := newTestIngestor(t, store, nil)
	_, err := in.Ingest(context.Background(), "d1", fixtureBatch(t))
	requireCode(t, err, connect.CodeUnavailable)

	other := fixtureBatch(t)
	other.Streams = other.Streams[1:]
	_, err = in.Ingest(context.Background(), "d1", other)
	requireCode(t, err, connect.CodeAlreadyExists)
}

func TestIngestRecovery(t *testing.T) {
	tests := []struct {
		name     string
		op       string
		after    bool
		wantRows int // physical rows once the retry succeeded
	}{
		{"lookup fails", "deliveries", false, fixtureEvents},
		{"pending write fails", "record_pending", false, fixtureEvents},
		{"pending written, response lost", "record_pending", true, fixtureEvents},
		{"events not stored", "insert", false, fixtureEvents},
		{"events stored, response lost", "insert", true, 2 * fixtureEvents}, // physical duplicate rows
		{"commit fails", "record_committed", false, 2 * fixtureEvents},
		{"commit written, response lost", "record_committed", true, fixtureEvents},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newMemStore()
			store.fail[tt.op] = failure{nth: 1, after: tt.after}
			batch := fixtureBatch(t)

			in := newTestIngestor(t, store, nil)
			_, err := in.Ingest(context.Background(), "d1", batch)
			requireCode(t, err, connect.CodeUnavailable)
			if err != nil && strings.Contains(err.Error(), "injected") {
				t.Fatal("storage error leaked to the caller")
			}

			// The receiver restarts: a fresh Ingestor over the same storage
			// handles the gateway's retry with the same delivery id.
			in = newTestIngestor(t, store, nil)
			res, err := in.Ingest(context.Background(), "d1", batch)
			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			if res.Accepted != fixtureEvents && !res.Duplicate {
				t.Fatalf("retry result = %+v", res)
			}
			if store.distinct() != fixtureEvents {
				t.Fatalf("distinct events = %d, want %d", store.distinct(), fixtureEvents)
			}
			if store.physical() != tt.wantRows {
				t.Fatalf("physical rows = %d, want %d", store.physical(), tt.wantRows)
			}

			// A further replay is acknowledged as a duplicate and writes nothing.
			res, err = in.Ingest(context.Background(), "d1", batch)
			if err != nil || !res.Duplicate {
				t.Fatalf("replay = %+v, %v", res, err)
			}
			if store.physical() != tt.wantRows {
				t.Fatalf("replay wrote rows: %d", store.physical())
			}
		})
	}
}

func TestIngestConcurrentRedelivery(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, nil)
	batch := fixtureBatch(t)

	const workers = 24
	var wg sync.WaitGroup
	var mu sync.Mutex
	duplicates := 0
	errs := []error{}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := in.Ingest(context.Background(), "d1", batch)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
			}
			if res.Duplicate {
				duplicates++
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("errors: %v", errs)
	}
	if duplicates != workers-1 {
		t.Fatalf("duplicates = %d, want %d", duplicates, workers-1)
	}
	if store.physical() != fixtureEvents {
		t.Fatalf("physical rows = %d, want %d", store.physical(), fixtureEvents)
	}
}

// TestIngestNoFromPrefix covers V2Ray stdout lines whose source endpoint follows
// the timestamp without a "from" prefix: valid hostname events must reach the
// store, everything else is skipped with its usual reason.
func TestIngestNoFromPrefix(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, nil)
	lines := []string{
		"2026/12/03 12:40:00.123456 192.0.2.10:45678 accepted tcp:example.net:443 email: smoke@example.net#vless",
		"2026/12/03 12:40:01.123456 [2001:db8::10]:45678 accepted tcp:www.example.org:443 email: Smoke@Example.net#vmess",
		"2026/12/03 12:40:02 192.0.2.10:45678 accepted tcp:198.51.100.7:443 email: smoke@example.net#vless", // IP target
		"2026/12/03 12:40:03 192.0.2.10:45678 accepted tcp:example.net:443",                                 // no account
		"2026/12/03 12:40:04 192.0.2.10:45678 accepted tcp:bad_$host.example:443 email: smoke@example.net",  // invalid domain
		"2026/12/03 12:40:05 192.0.2.10:45678 rejected proxy/vless: invalid user",
		"2026/12/03 12:40:06 garbage accepted tcp:example.net:443 email: smoke@example.net",
	}
	entries := make([]Entry, len(lines))
	for i, l := range lines {
		entries[i] = Entry{TimeNano: int64(i + 1), Line: l}
	}
	b := Batch{Streams: []Stream{NewStream(map[string]string{"node_id": "hk-1"}, entries)}}
	res, err := in.Ingest(context.Background(), "d-nofrom", b)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted != 2 {
		t.Fatalf("accepted = %d, want 2 (result %+v)", res.Accepted, res)
	}
	wantSkipped := map[string]uint64{
		SkipIPDestination: 1, SkipNoAccount: 1, SkipInvalidDomain: 1, SkipRejected: 1, SkipMalformed: 1,
	}
	for k, v := range wantSkipped {
		if res.Skipped[k] != v {
			t.Errorf("skipped[%s] = %d, want %d", k, res.Skipped[k], v)
		}
	}
	got := store.sortedEventKeys()
	want := []string{
		"hk-1|smoke@example.net|example.net|example.net",
		"hk-1|smoke@example.net|www.example.org|example.org",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestIngestValidation(t *testing.T) {
	batchWith := func(labels map[string]string, lines ...string) Batch {
		entries := make([]Entry, len(lines))
		for i, l := range lines {
			entries[i] = Entry{TimeNano: int64(i + 1), Line: l}
		}
		return Batch{Streams: []Stream{NewStream(labels, entries)}}
	}
	line := "2026/12/03 00:00:10 from tcp:1.2.3.4:5 accepted tcp:example.com:443 [a -> b] email: u@x.com"
	good := map[string]string{"node_id": "hk-1"}

	tests := []struct {
		name   string
		id     string
		batch  Batch
		mutate func(*Config)
		want   connect.Code
	}{
		{"missing id", "", batchWith(good, line), nil, connect.CodeInvalidArgument},
		{"id with space", "a b", batchWith(good, line), nil, connect.CodeInvalidArgument},
		{"id too long", string(make([]byte, 200)), batchWith(good, line), nil, connect.CodeInvalidArgument},
		{"no streams", "d", Batch{}, nil, connect.CodeInvalidArgument},
		{"no entries", "d", batchWith(good), nil, connect.CodeInvalidArgument},
		{"missing node label", "d", batchWith(map[string]string{"service": "v2ray"}, line), nil, connect.CodeInvalidArgument},
		{"unsafe node label", "d", batchWith(map[string]string{"node_id": "a b"}, line), nil, connect.CodeInvalidArgument},
		{"unknown node", "d", batchWith(map[string]string{"node_id": "zz"}, line), nil, connect.CodeInvalidArgument},
		{"node label in the wrong case", "d", batchWith(map[string]string{"node_id": "HK-1"}, line), nil, connect.CodeInvalidArgument},
		{"too many entries", "d", batchWith(good, line, line, line),
			func(c *Config) { c.Access.MaxEntries = 2 }, connect.CodeResourceExhausted},
		{"too many streams", "d", Batch{Streams: []Stream{batchWith(good, line).Streams[0], batchWith(good, line).Streams[0]}},
			func(c *Config) { c.Access.MaxStreams = 1 }, connect.CodeResourceExhausted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newMemStore()
			in := newTestIngestor(t, store, tt.mutate)
			_, err := in.Ingest(context.Background(), tt.id, tt.batch)
			requireCode(t, err, tt.want)
			if store.physical() != 0 || len(store.deliveries) != 0 {
				t.Fatal("an invalid delivery must not touch storage or take an idempotency slot")
			}
		})
	}
}

func TestIngestNodeMapAndCustomLabel(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, func(c *Config) {
		c.Access.Node.Label = "instance"
		c.Access.Node.Map = map[string]string{"10.0.0.1:9100": "hk-1"}
	})
	line := "2026/12/03 00:00:10 from tcp:1.2.3.4:5 accepted tcp:example.com:443 [a -> b] email: u@x.com"
	b := Batch{Streams: []Stream{NewStream(map[string]string{"instance": "10.0.0.1:9100"}, []Entry{{TimeNano: 1, Line: line}})}}
	if _, err := in.Ingest(context.Background(), "d", b); err != nil {
		t.Fatal(err)
	}
	if store.events[0].NodeID != "hk-1" {
		t.Fatalf("node = %q", store.events[0].NodeID)
	}
}

func TestIngestOversizeLineSkipped(t *testing.T) {
	store := newMemStore()
	in := newTestIngestor(t, store, func(c *Config) { c.Access.MaxLineBytes = 10 })
	b := Batch{Streams: []Stream{NewStream(map[string]string{"node_id": "n"}, []Entry{{TimeNano: 1, Line: "0123456789ab"}})}}
	res, err := in.Ingest(context.Background(), "d", b)
	if err != nil || res.Skipped[SkipOversizeLine] != 1 || res.Accepted != 0 {
		t.Fatalf("res = %+v err = %v", res, err)
	}
}

func TestConfigValidation(t *testing.T) {
	bad := []struct {
		name string
		env  map[string]string
		mut  func(*Config)
	}{
		{"short token", map[string]string{"T_INGEST": "short", "T_QUERY": testQueryToken}, nil},
		{"same token", map[string]string{"T_INGEST": testIngestToken, "T_QUERY": testIngestToken}, nil},
		{"missing token", map[string]string{"T_INGEST": testIngestToken}, nil},
		{"no node map", nil, func(c *Config) { c.Access.Node.Map = nil }},
		{"no clickhouse", nil, func(c *Config) { c.Access.ClickHouse.Addr = nil }},
		{"bad timezone", nil, func(c *Config) { c.Access.LogTimezone = "Mars/Base" }},
		{"bad node map", nil, func(c *Config) { c.Access.Node.Map = map[string]string{"a": "b c"} }},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			env := tt.env
			if env == nil {
				env = map[string]string{"T_INGEST": testIngestToken, "T_QUERY": testQueryToken}
			}
			cfg := &Config{Access: Settings{
				IngestTokenEnv: "T_INGEST", QueryTokenEnv: "T_QUERY",
				Node:       NodeSettings{Map: map[string]string{"hk-1": "hk-1"}},
				ClickHouse: ClickHouseSettings{Addr: []string{"x:9000"}},
			}}
			if tt.mut != nil {
				tt.mut(cfg)
			}
			if err := cfg.resolve(func(k string) string { return env[k] }); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

func TestMetricsCarryNoSensitiveLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	cfg := testConfig(t, nil)
	in := NewIngestor(newMemStore(), cfg.Access, cfg.LogLocation(), NewMetrics(reg))
	if _, err := in.Ingest(context.Background(), "d1", fixtureBatch(t)); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil || len(families) == 0 {
		t.Fatalf("gather: %v (%d families)", err, len(families))
	}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				v := l.GetValue()
				for _, secret := range []string{"loxcloud", "google", "hk-1", "us-1", testIngestToken, testQueryToken} {
					if strings.Contains(v, secret) {
						t.Errorf("metric %s label %s=%q exposes %q", f.GetName(), l.GetName(), v, secret)
					}
				}
			}
		}
	}
}

func TestRetentionBounds(t *testing.T) {
	for _, days := range []int{-1, MaxRetentionDays + 1} {
		cfg := &Config{Access: Settings{
			IngestTokenEnv: "T_INGEST", QueryTokenEnv: "T_QUERY",
			Node:       NodeSettings{Map: map[string]string{"hk-1": "hk-1"}},
			ClickHouse: ClickHouseSettings{Addr: []string{"x:9000"}, EventRetentionDays: days},
		}}
		env := map[string]string{"T_INGEST": testIngestToken, "T_QUERY": testQueryToken}
		if err := cfg.resolve(func(k string) string { return env[k] }); err == nil {
			t.Errorf("retention %d must be rejected", days)
		}
	}
}

// Both entry points accept exactly the same timestamp range, including the
// last second below math.MaxInt64 nanoseconds.
func TestTimestampRangeIsSharedByBothEntryPoints(t *testing.T) {
	const maxNano int64 = math.MaxInt64
	sec, nanos := maxNano/int64(time.Second), int32(maxNano%int64(time.Second))
	tests := []struct {
		name  string
		sec   int64
		nanos int32
		ok    bool
	}{
		{"epoch", 0, 0, true},
		{"max int64 ns", sec, nanos, true},
		{"max-1 ns", sec, nanos - 1, true},
		{"one ns over", sec, nanos + 1, false},
		{"next second", sec + 1, 0, false},
		{"first second of the last window", sec - 1, 999_999_999, true},
		{"negative", -1, 0, false},
		{"bad nanos", 1, 1_000_000_000, false},
	}
	for _, tt := range tests {
		ns, got := checkLokiTime(tt.sec, tt.nanos)
		if got != tt.ok {
			t.Errorf("%s: Connect accepts = %v, want %v", tt.name, got, tt.ok)
		}
		if !tt.ok || tt.nanos < 0 || tt.nanos >= 1_000_000_000 {
			continue
		}
		// The webhook parses the same instant from its decimal string.
		body := []byte(fmt.Sprintf(`{"streams":[{"stream":{"node_id":"n"},"values":[["%d","x"]]}]}`, ns))
		b, err := ParseLokiPush(body)
		if err != nil || b.Streams[0].Entries[0].TimeNano != ns {
			t.Errorf("%s: webhook rejected %d: %v", tt.name, ns, err)
		}
	}
	// One past the int64 range does not parse as a webhook timestamp either.
	body := []byte(`{"streams":[{"stream":{"node_id":"n"},"values":[["9223372036854775808","x"]]}]}`)
	if _, err := ParseLokiPush(body); err == nil {
		t.Error("the webhook must reject 9223372036854775808")
	}
}

func TestWebhookEnvelopeStrictness(t *testing.T) {
	bad := map[string]string{
		"null line":            `[["1",null]]`,
		"number line":          `[["1",5]]`,
		"object line":          `[["1",{}]]`,
		"null timestamp":       `[[null,"x"]]`,
		"number timestamp":     `[[1,"x"]]`,
		"one field":            `[["1"]]`,
		"empty array":          `[[]]`,
		"four fields":          `[["1","x",{},{}]]`,
		"metadata is a string": `[["1","x","meta"]]`,
		"metadata is an array": `[["1","x",[]]]`,
		"metadata is null":     `[["1","x",null]]`,
		"negative timestamp":   `[["-1","x"]]`,
		"decimal timestamp":    `[["1.5","x"]]`,
	}
	for name, values := range bad {
		body := `{"streams":[{"stream":{"node_id":"n"},"values":` + values + `}]}`
		if _, err := ParseLokiPush([]byte(body)); err == nil {
			t.Errorf("%s: expected an invalid envelope", name)
		} else if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: code = %v", name, connect.CodeOf(err))
		}
	}
	good := `{"streams":[{"stream":{"node_id":"n"},"values":[["1","x"],["2","y",{"k":"v"}],["3",""]]}]}`
	b, err := ParseLokiPush([]byte(good))
	if err != nil || b.EntryCount() != 3 {
		t.Fatalf("good envelope: %v", err)
	}
}

// Neither logs nor responses may carry the storage error text.
func TestStorageErrorsAreNotLogged(t *testing.T) {
	const marker = "SECRET-DB-DETAIL-4711"
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	store := newMemStore()
	store.err = fmt.Errorf("code: 62, message: Syntax error near %s: %w", marker, ErrStoreUnavailable)
	store.fail["insert"] = failure{nth: 1, err: errors.New("INSERT failed: " + marker)}
	cfg := testConfig(t, nil)
	h := NewHandlers(cfg, store, NewMetrics(prometheus.NewRegistry()))

	// Ingest path.
	_, err := h.Ingestor.Ingest(context.Background(), "d1", fixtureBatch(t))
	requireCode(t, err, connect.CodeUnavailable)
	if strings.Contains(err.Error(), marker) {
		t.Fatal("ingest response leaked the storage error")
	}
	// Query path: unavailable, timeout and cancel flavours.
	for _, e := range []error{store.err, fmt.Errorf("%w: %s", ErrQueryTimeout, marker), fmt.Errorf("%s: %w", marker, context.DeadlineExceeded)} {
		store.err = e
		_, err := h.query.GetSummary(context.Background(), connect.NewRequest(&accessv1.GetSummaryRequest{Filter: filterOf(nil)}))
		if err == nil || strings.Contains(err.Error(), marker) {
			t.Fatalf("query response: %v", err)
		}
	}
	out := logs.String()
	if strings.Contains(out, marker) {
		t.Fatalf("the storage error text reached the log:\n%s", out)
	}
	for _, want := range []string{"rpc=GetSummary", "kind=storage_error", "kind=timeout", "op=\"insert events\""} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}
