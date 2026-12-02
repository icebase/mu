package accessreceiver

// These tests run against a real ClickHouse server. Set
// MU_ACCESS_TEST_CLICKHOUSE_ADDR (for example 127.0.0.1:9000) to enable them;
// each test creates and drops its own database.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/types/known/timestamppb"

	accessv1 "github.com/icebase/mu/proto/access/v1"
)

const chAddrEnv = "MU_ACCESS_TEST_CLICKHOUSE_ADDR"

type chEnv struct {
	store *ClickHouseStore
	cfg   *Config
	db    string
}

func newCHEnv(t *testing.T) *chEnv {
	t.Helper()
	addr := os.Getenv(chAddrEnv)
	if addr == "" {
		t.Skipf("%s not set", chAddrEnv)
	}
	ctx := context.Background()
	admin, err := clickhouse.Open(&clickhouse.Options{Addr: []string{addr}, Auth: clickhouse.Auth{Database: "default", Username: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	db := fmt.Sprintf("mu_access_test_%d", time.Now().UnixNano())
	if err := admin.Exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		_ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db)
		_ = admin.Close()
	})

	cfg := testConfig(t, func(c *Config) {
		c.Access.ClickHouse = ClickHouseSettings{
			Addr: []string{addr}, Database: db, AutoCreateSchema: true,
			// Effectively no TTL, so fixture timestamps never expire under the test.
			EventRetentionDays: 3650, DeliveryRetentionDays: 3650,
			QueryTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		}
	})
	store, err := OpenClickHouse(ctx, cfg.Access.ClickHouse)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &chEnv{store: store, cfg: cfg, db: db}
}

func (e *chEnv) rows(t *testing.T) uint64 {
	t.Helper()
	var n uint64
	if err := e.store.conn.QueryRow(context.Background(), "SELECT count() FROM "+eventsTable).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *chEnv) ingestor(t *testing.T, store Store) *Ingestor {
	t.Helper()
	return NewIngestor(store, e.cfg.Access, e.cfg.LogLocation(), NewMetrics(prometheus.NewRegistry()))
}

func TestClickHouseSchemaIsIdempotent(t *testing.T) {
	e := newCHEnv(t)
	if err := e.store.EnsureSchema(context.Background(), 90, 7); err != nil {
		t.Fatalf("second EnsureSchema: %v", err)
	}
	var ttl string
	err := e.store.conn.QueryRow(context.Background(),
		"SELECT engine_full FROM system.tables WHERE database = ? AND name = ?", e.db, eventsTable).Scan(&ttl)
	if err != nil || ttl == "" {
		t.Fatalf("engine_full = %q, %v", ttl, err)
	}
}

func rangeFilter(from, to time.Time) *accessv1.AccessFilter {
	return &accessv1.AccessFilter{From: timestamppb.New(from), To: timestamppb.New(to)}
}

// The end-to-end flow: fixture -> replay with the same id over both entry
// points -> every query through the generated client, counted exactly once.
func TestClickHouseEndToEnd(t *testing.T) {
	e := newCHEnv(t)
	srv := testServer(t, e.cfg, e.store)
	ctx := context.Background()
	body := readFixture(t, "loki_push.json")

	if resp := webhookPost(t, srv, testIngestToken, "fixture-1", body, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("webhook status = %d", resp.StatusCode)
	}
	// Replay through the webhook and through the Connect handler.
	if resp := webhookPost(t, srv, testIngestToken, "fixture-1", body, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("webhook replay status = %d", resp.StatusCode)
	}
	creq := &accessv1.IngestLokiPushRequest{}
	for _, s := range fixtureBatch(t).Streams {
		ps := &accessv1.LokiStream{Labels: map[string]string{}}
		for _, l := range s.Labels {
			ps.Labels[l.Key] = l.Value
		}
		for _, en := range s.Entries {
			ps.Entries = append(ps.Entries, &accessv1.LokiEntry{Time: timestamppb.New(time.Unix(0, en.TimeNano)), Line: en.Line})
		}
		creq.Streams = append(creq.Streams, ps)
	}
	req := connect.NewRequest(creq)
	req.Header().Set(IdempotencyHeader, "fixture-1")
	resp, err := ingestClient(srv, bearer(testIngestToken)).IngestLokiPush(ctx, req)
	if err != nil || !resp.Msg.GetDuplicate() || resp.Msg.GetAcceptedEvents() != fixtureEvents {
		t.Fatalf("connect replay = %v, %v", resp, err)
	}
	if got := e.rows(t); got != fixtureEvents {
		t.Fatalf("physical rows = %d, want %d", got, fixtureEvents)
	}

	q := queryClient(srv, bearer(testQueryToken))
	from := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)

	t.Run("GetSummary", func(t *testing.T) {
		r, err := q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: rangeFilter(from, to)}))
		if err != nil {
			t.Fatal(err)
		}
		m := r.Msg
		if m.GetRequestCount() != 6 || m.GetUniqueDomains() != 4 || m.GetUniqueRootDomains() != 4 ||
			m.GetUniqueAccounts() != 3 || m.GetActiveNodes() != 2 {
			t.Fatalf("summary = %v", m)
		}
	})

	t.Run("GetTimeSeries", func(t *testing.T) {
		counts := func(tz string, bucket accessv1.Bucket, f *accessv1.AccessFilter) (*accessv1.GetTimeSeriesResponse, map[int64]uint64) {
			r, err := q.GetTimeSeries(ctx, connect.NewRequest(&accessv1.GetTimeSeriesRequest{Filter: f, Bucket: bucket, Timezone: tz}))
			if err != nil {
				t.Fatalf("%s: %v", tz, err)
			}
			m := map[int64]uint64{}
			for _, it := range r.Msg.GetItems() {
				m[it.GetBucketStart().AsTime().Unix()] = it.GetRequestCount()
			}
			return r.Msg, m
		}
		at := func(h, m int, day int) int64 { return time.Date(2026, 12, day, h, m, 0, 0, time.UTC).Unix() }

		// UTC hours: 9 buckets, empty ones zero-filled, ascending.
		msg, m := counts("", accessv1.Bucket_BUCKET_UNSPECIFIED, rangeFilter(from, to))
		if msg.GetTimezone() != "UTC" || msg.GetBucket() != accessv1.Bucket_BUCKET_HOUR || len(msg.GetItems()) != 9 {
			t.Fatalf("response = %v", msg)
		}
		if m[at(16, 0, 2)] != 5 || m[at(0, 0, 3)] != 1 || m[at(17, 0, 2)] != 0 {
			t.Fatalf("utc hours = %v", m)
		}
		for i := 1; i < len(msg.GetItems()); i++ {
			if !msg.GetItems()[i].GetBucketStart().AsTime().After(msg.GetItems()[i-1].GetBucketStart().AsTime()) {
				t.Fatal("buckets must ascend")
			}
		}

		// Shanghai days: the whole window is one local day (starts 16:00Z).
		msg, m = counts("Asia/Shanghai", accessv1.Bucket_BUCKET_DAY, rangeFilter(from, to))
		if len(msg.GetItems()) != 1 || m[at(16, 0, 2)] != 6 {
			t.Fatalf("shanghai days = %v", msg)
		}
		// UTC days split the same data in two.
		_, m = counts("UTC", accessv1.Bucket_BUCKET_DAY, rangeFilter(from, to))
		if len(m) != 2 || m[at(0, 0, 2)] != 5 || m[at(0, 0, 3)] != 1 {
			t.Fatalf("utc days = %v", m)
		}
		// Shanghai hours.
		msg, m = counts("Asia/Shanghai", accessv1.Bucket_BUCKET_HOUR, rangeFilter(from, to))
		if len(msg.GetItems()) != 9 || m[at(16, 0, 2)] != 5 || m[at(0, 0, 3)] != 1 {
			t.Fatalf("shanghai hours = %v", m)
		}
		// Kolkata (+05:30): local whole hours start at :30 UTC. The first
		// bucket contains `from`; the first/last buckets only count rows inside
		// the window.
		msg, m = counts("Asia/Kolkata", accessv1.Bucket_BUCKET_HOUR, rangeFilter(from, to))
		if m[at(15, 30, 2)] != 4 || m[at(16, 30, 2)] != 1 || m[at(23, 30, 2)] != 1 {
			t.Fatalf("kolkata hours = %v", m)
		}
		if first := msg.GetItems()[0].GetBucketStart().AsTime(); !first.Equal(time.Date(2026, 12, 2, 15, 30, 0, 0, time.UTC)) {
			t.Fatalf("kolkata first bucket = %v", first)
		}
		// A window that starts mid-bucket only counts rows inside it.
		_, m = counts("UTC", accessv1.Bucket_BUCKET_HOUR,
			rangeFilter(time.Date(2026, 12, 2, 16, 0, 11, 0, time.UTC), time.Date(2026, 12, 2, 16, 30, 0, 0, time.UTC)))
		if m[at(16, 0, 2)] != 3 { // 16:00:11 (incl.), 16:00:15 x2; the 16:30:00 row is excluded
			t.Fatalf("partial window = %v", m)
		}
	})

	t.Run("ListTopDomains", func(t *testing.T) {
		r, err := q.ListTopDomains(ctx, connect.NewRequest(&accessv1.ListTopDomainsRequest{Filter: rangeFilter(from, to)}))
		if err != nil {
			t.Fatal(err)
		}
		if r.Msg.GetGroupBy() != accessv1.DomainGroupBy_DOMAIN_GROUP_BY_ROOT_DOMAIN {
			t.Fatalf("group_by = %v", r.Msg.GetGroupBy())
		}
		// Ties (2/2 and 1/1) are ordered by key ascending.
		wantTop(t, domainItems(r.Msg.GetItems()), []string{"example.co.uk=2", "google.com=2", "b.github.io=1", "example.com=1"})

		r, err = q.ListTopDomains(ctx, connect.NewRequest(&accessv1.ListTopDomainsRequest{
			Filter: rangeFilter(from, to), GroupBy: accessv1.DomainGroupBy_DOMAIN_GROUP_BY_HOST, Limit: 3}))
		if err != nil {
			t.Fatal(err)
		}
		wantTop(t, domainItems(r.Msg.GetItems()), []string{"cdn.example.co.uk=2", "www.google.com=2", "a.b.github.io=1"})
	})

	t.Run("ListTopAccounts and ListTopNodes", func(t *testing.T) {
		a, err := q.ListTopAccounts(ctx, connect.NewRequest(&accessv1.ListTopAccountsRequest{Filter: rangeFilter(from, to)}))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, it := range a.Msg.GetItems() {
			got = append(got, fmt.Sprintf("%s=%d", it.GetAccount(), it.GetRequestCount()))
		}
		wantTop(t, got, []string{"u1@loxcloud.com=3", "u2@loxcloud.com=2", "u3@loxcloud.com=1"})

		n, err := q.ListTopNodes(ctx, connect.NewRequest(&accessv1.ListTopNodesRequest{Filter: rangeFilter(from, to), Limit: 1}))
		if err != nil {
			t.Fatal(err)
		}
		if len(n.Msg.GetItems()) != 1 || n.Msg.GetItems()[0].GetNodeId() != "hk-1" || n.Msg.GetItems()[0].GetRequestCount() != 4 {
			t.Fatalf("top nodes = %v", n.Msg)
		}
	})

	t.Run("filters", func(t *testing.T) {
		count := func(mut func(*accessv1.AccessFilter)) uint64 {
			f := rangeFilter(from, to)
			mut(f)
			r, err := q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: f}))
			if err != nil {
				t.Fatal(err)
			}
			return r.Msg.GetRequestCount()
		}
		tests := []struct {
			name string
			mut  func(*accessv1.AccessFilter)
			want uint64
		}{
			{"node", func(f *accessv1.AccessFilter) { f.NodeIds = []string{"us-1"} }, 2},
			{"nodes OR", func(f *accessv1.AccessFilter) { f.NodeIds = []string{"us-1", "hk-1", "zz"} }, 6},
			{"account merges vmess and #vless", func(f *accessv1.AccessFilter) { f.Accounts = []string{"U1@LOXCLOUD.com#vless"} }, 3},
			{"accounts OR", func(f *accessv1.AccessFilter) { f.Accounts = []string{"u1@loxcloud.com", "u3@loxcloud.com"} }, 4},
			{"backend_email exact with suffix", func(f *accessv1.AccessFilter) { f.BackendEmail = "U1@LoxCloud.com#vless" }, 1},
			{"backend_email exact without suffix", func(f *accessv1.AccessFilter) { f.BackendEmail = "u1@loxcloud.com" }, 1},
			{"domain normalized", func(f *accessv1.AccessFilter) { f.Domain = "WWW.google.com." }, 2},
			{"root_domain", func(f *accessv1.AccessFilter) { f.RootDomain = "example.co.uk" }, 2},
			{"AND node+account", func(f *accessv1.AccessFilter) { f.NodeIds = []string{"us-1"}; f.Accounts = []string{"u1@loxcloud.com"} }, 1},
			{"AND everything", func(f *accessv1.AccessFilter) {
				f.NodeIds = []string{"hk-1"}
				f.Accounts = []string{"u1@loxcloud.com"}
				f.BackendEmail = "U1@LoxCloud.com#vless"
				f.Domain = "www.google.com"
				f.RootDomain = "google.com"
			}, 1},
			{"AND with no match", func(f *accessv1.AccessFilter) { f.NodeIds = []string{"hk-1"}; f.Domain = "api.example.com" }, 0},
			{"a value that looks like SQL", func(f *accessv1.AccessFilter) { f.NodeIds = []string{"x' OR '1'='1"} }, 0},
		}
		for _, tt := range tests {
			if got := count(tt.mut); got != tt.want {
				t.Errorf("%s: count = %d, want %d", tt.name, got, tt.want)
			}
		}
	})

	t.Run("time boundaries are [from, to)", func(t *testing.T) {
		first := time.Date(2026, 12, 2, 16, 0, 10, 123456000, time.UTC) // the first fixture event
		count := func(f, to time.Time) uint64 {
			r, err := q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: rangeFilter(f, to)}))
			if err != nil {
				t.Fatal(err)
			}
			return r.Msg.GetRequestCount()
		}
		if got := count(from, first); got != 0 {
			t.Errorf("to == event time must exclude it: %d", got)
		}
		if got := count(from, first.Add(time.Microsecond)); got != 1 {
			t.Errorf("to just after the event must include it: %d", got)
		}
		if got := count(first, first.Add(time.Second)); got != 2 { // 10.123456 (incl.) and 11.000000
			t.Errorf("from == event time must include it: %d", got)
		}
		if got := count(first.Add(time.Nanosecond), first.Add(time.Second)); got != 1 {
			t.Errorf("from just after the event must exclude it: %d", got)
		}
	})

	t.Run("empty data", func(t *testing.T) {
		pf, pt := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2020, 1, 1, 3, 0, 0, 0, time.UTC)
		s, err := q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: rangeFilter(pf, pt)}))
		if err != nil || s.Msg.GetRequestCount() != 0 || s.Msg.GetUniqueDomains() != 0 || s.Msg.GetActiveNodes() != 0 {
			t.Fatalf("summary = %v, %v", s, err)
		}
		d, err := q.ListTopDomains(ctx, connect.NewRequest(&accessv1.ListTopDomainsRequest{Filter: rangeFilter(pf, pt)}))
		if err != nil || len(d.Msg.GetItems()) != 0 {
			t.Fatalf("domains = %v, %v", d, err)
		}
		ts, err := q.GetTimeSeries(ctx, connect.NewRequest(&accessv1.GetTimeSeriesRequest{Filter: rangeFilter(pf, pt)}))
		if err != nil || len(ts.Msg.GetItems()) != 3 {
			t.Fatalf("time series = %v, %v", ts, err)
		}
		for _, it := range ts.Msg.GetItems() {
			if it.GetRequestCount() != 0 {
				t.Fatal("empty window must yield zero buckets")
			}
		}
	})

	t.Run("a conflicting replay is rejected", func(t *testing.T) {
		other := bytes.Replace(body, []byte("1796200000000000001"), []byte("1796200000000000077"), 1)
		if resp := webhookPost(t, srv, testIngestToken, "fixture-1", other, nil); resp.StatusCode != http.StatusConflict {
			t.Fatalf("status = %d, want 409", resp.StatusCode)
		}
	})
}

func domainItems(items []*accessv1.TopDomainItem) []string {
	var out []string
	for _, it := range items {
		out = append(out, fmt.Sprintf("%s=%d", it.GetDomain(), it.GetRequestCount()))
	}
	return out
}

func wantTop(t *testing.T, got, want []string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// failingStore wraps a real store to simulate crashes and lost responses.
type failingStore struct {
	Store
	mu                    sync.Mutex
	insertAppliedThenFail int // number of InsertEvents calls that apply and then report failure
	commitAppliedThenFail int
}

func (s *failingStore) InsertEvents(ctx context.Context, ev []Event) error {
	if err := s.Store.InsertEvents(ctx, ev); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.insertAppliedThenFail > 0 {
		s.insertAppliedThenFail--
		return errors.New("response lost")
	}
	return nil
}

func (s *failingStore) RecordDelivery(ctx context.Context, d Delivery) error {
	if err := s.Store.RecordDelivery(ctx, d); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Status == DeliveryCommitted && s.commitAppliedThenFail > 0 {
		s.commitAppliedThenFail--
		return errors.New("response lost")
	}
	return nil
}

func summaryCount(t *testing.T, st Store) uint64 {
	t.Helper()
	s, err := st.Summary(context.Background(), Filter{
		From: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s.RequestCount
}

func TestClickHouseRecoveryAndConcurrency(t *testing.T) {
	ctx := context.Background()

	t.Run("events stored but response lost, then receiver restart", func(t *testing.T) {
		e := newCHEnv(t)
		fs := &failingStore{Store: e.store, insertAppliedThenFail: 1}
		_, err := e.ingestor(t, fs).Ingest(ctx, "d1", fixtureBatch(t))
		requireCode(t, err, connect.CodeUnavailable)
		if e.rows(t) != fixtureEvents {
			t.Fatalf("rows = %d", e.rows(t))
		}
		// Restart: a new Ingestor, same storage. The retry writes the rows again.
		res, err := e.ingestor(t, e.store).Ingest(ctx, "d1", fixtureBatch(t))
		if err != nil || res.Accepted != fixtureEvents {
			t.Fatalf("retry = %+v, %v", res, err)
		}
		if e.rows(t) != 2*fixtureEvents {
			t.Fatalf("expected physical duplicates after the retry, rows = %d", e.rows(t))
		}
		// ... and queries still count each event once.
		if got := summaryCount(t, e.store); got != fixtureEvents {
			t.Fatalf("summary = %d, want %d", got, fixtureEvents)
		}
		ranked, err := e.store.TopNodes(ctx, Filter{
			From: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}, 10)
		if err != nil || len(ranked) != 2 || ranked[0].Count != 4 || ranked[1].Count != 2 {
			t.Fatalf("top nodes = %v, %v", ranked, err)
		}
		ts, err := e.store.TimeSeries(ctx, Filter{
			From: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}, BucketHour, time.UTC)
		var total uint64
		for _, b := range ts {
			total += b.Count
		}
		if err != nil || total != fixtureEvents {
			t.Fatalf("time series total = %d, %v", total, err)
		}
	})

	t.Run("commit lost", func(t *testing.T) {
		e := newCHEnv(t)
		fs := &failingStore{Store: e.store, commitAppliedThenFail: 1}
		_, err := e.ingestor(t, fs).Ingest(ctx, "d1", fixtureBatch(t))
		requireCode(t, err, connect.CodeUnavailable)
		res, err := e.ingestor(t, e.store).Ingest(ctx, "d1", fixtureBatch(t))
		if err != nil || !res.Duplicate {
			t.Fatalf("retry = %+v, %v", res, err)
		}
		if e.rows(t) != fixtureEvents || summaryCount(t, e.store) != fixtureEvents {
			t.Fatalf("rows = %d", e.rows(t))
		}
	})

	t.Run("concurrent redelivery through two receivers", func(t *testing.T) {
		e := newCHEnv(t)
		a, b := e.ingestor(t, e.store), e.ingestor(t, e.store) // two replicas: no shared in-process lock
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(in *Ingestor) {
				defer wg.Done()
				if _, err := in.Ingest(ctx, "d1", fixtureBatch(t)); err != nil {
					errs <- err
				}
			}([]*Ingestor{a, b}[i%2])
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("ingest: %v", err)
		}
		if got := summaryCount(t, e.store); got != fixtureEvents {
			t.Fatalf("summary = %d, want %d (rows %d)", got, fixtureEvents, e.rows(t))
		}
		// A different payload under the same id is rejected by both.
		other := fixtureBatch(t)
		other.Streams = other.Streams[:1]
		for _, in := range []*Ingestor{a, b} {
			_, err := in.Ingest(ctx, "d1", other)
			requireCode(t, err, connect.CodeAlreadyExists)
		}
	})

	t.Run("clickhouse unavailable", func(t *testing.T) {
		e := newCHEnv(t)
		in := e.ingestor(t, e.store)
		if err := e.store.Close(); err != nil {
			t.Fatal(err)
		}
		_, err := in.Ingest(ctx, "d1", fixtureBatch(t))
		requireCode(t, err, connect.CodeUnavailable)

		q := NewQueryHandler(e.store, time.Second, nil)
		_, err = q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: rangeFilter(qFrom, qTo)}))
		requireCode(t, err, connect.CodeUnavailable)
	})
}

func TestClickHouseQueryTimeout(t *testing.T) {
	e := newCHEnv(t)
	ctx := context.Background()

	// An already expired deadline maps to DeadlineExceeded.
	q := NewQueryHandler(e.store, time.Nanosecond, nil)
	_, err := q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: rangeFilter(qFrom, qTo)}))
	requireCode(t, err, connect.CodeDeadlineExceeded)

	// The server-side max_execution_time (TIMEOUT_EXCEEDED) is recognised too.
	slow := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"max_execution_time": 1}))
	err = e.store.conn.Exec(slow, "SELECT sleepEachRow(0.3) FROM numbers(10) FORMAT Null")
	if err == nil {
		t.Fatal("expected a timeout from ClickHouse")
	}
	if got := wrapErr("test", err); !errors.Is(got, ErrQueryTimeout) {
		t.Fatalf("ClickHouse timeout was classified as %v", got)
	}
}
