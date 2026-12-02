package accessreceiver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	accessv1 "github.com/icebase/mu/proto/access/v1"
)

var (
	qFrom = time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	qTo   = qFrom.Add(9 * time.Hour)
)

func filterOf(mutate func(*accessv1.AccessFilter)) *accessv1.AccessFilter {
	f := &accessv1.AccessFilter{From: timestamppb.New(qFrom), To: timestamppb.New(qTo)}
	if mutate != nil {
		mutate(f)
	}
	return f
}

func TestQueryFilterValidation(t *testing.T) {
	many := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "v" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		}
		return out
	}
	tests := []struct {
		name string
		mut  func(*accessv1.AccessFilter)
		nil_ bool
		ok   bool
	}{
		{name: "valid", ok: true},
		{name: "nil filter", nil_: true},
		{name: "no from", mut: func(f *accessv1.AccessFilter) { f.From = nil }},
		{name: "no to", mut: func(f *accessv1.AccessFilter) { f.To = nil }},
		{name: "from == to", mut: func(f *accessv1.AccessFilter) { f.To = f.From }},
		{name: "from > to", mut: func(f *accessv1.AccessFilter) { f.From, f.To = f.To, f.From }},
		{name: "31 days exactly", mut: func(f *accessv1.AccessFilter) { f.To = timestamppb.New(qFrom.Add(31 * 24 * time.Hour)) }, ok: true},
		{name: "31 days + 1ns", mut: func(f *accessv1.AccessFilter) { f.To = timestamppb.New(qFrom.Add(31*24*time.Hour + 1)) }},
		{name: "invalid timestamp", mut: func(f *accessv1.AccessFilter) {
			f.To = &timestamppb.Timestamp{Seconds: qTo.Unix(), Nanos: -5}
		}},
		{name: "50 nodes", mut: func(f *accessv1.AccessFilter) { f.NodeIds = many(50) }, ok: true},
		{name: "51 nodes", mut: func(f *accessv1.AccessFilter) { f.NodeIds = many(51) }},
		{name: "empty node", mut: func(f *accessv1.AccessFilter) { f.NodeIds = []string{"a", ""} }},
		{name: "50 accounts", mut: func(f *accessv1.AccessFilter) { f.Accounts = many(50) }, ok: true},
		{name: "51 accounts", mut: func(f *accessv1.AccessFilter) { f.Accounts = many(51) }},
		{name: "account only a suffix", mut: func(f *accessv1.AccessFilter) { f.Accounts = []string{"#vless"} }},
		{name: "bad domain", mut: func(f *accessv1.AccessFilter) { f.Domain = "1.2.3.4" }},
		{name: "bad root domain", mut: func(f *accessv1.AccessFilter) { f.RootDomain = "a b.com" }},
		{name: "everything", ok: true, mut: func(f *accessv1.AccessFilter) {
			f.NodeIds = []string{"hk-1"}
			f.Accounts = []string{"u1@x.com"}
			f.BackendEmail = "u1@x.com#vless"
			f.Domain = "www.google.com"
			f.RootDomain = "google.com"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := filterOf(tt.mut)
			if tt.nil_ {
				f = nil
			}
			_, err := parseFilter(f)
			if tt.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tt.ok {
				requireCode(t, err, connect.CodeInvalidArgument)
			}
		})
	}
}

func TestQueryFilterNormalization(t *testing.T) {
	f, err := parseFilter(filterOf(func(f *accessv1.AccessFilter) {
		f.Accounts = []string{"U1@X.com#vless", "u1@x.com", "u2@x.com"}
		f.NodeIds = []string{"a", "a"}
		f.Domain = "WWW.Google.com."
		f.RootDomain = "Google.com"
		f.BackendEmail = "U1@X.com#vless"
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Accounts) != 2 || f.Accounts[0] != "u1@x.com" || f.Accounts[1] != "u2@x.com" {
		t.Errorf("accounts = %v", f.Accounts)
	}
	if len(f.NodeIDs) != 1 || f.Domain != "www.google.com" || f.RootDomain != "google.com" || f.BackendEmail != "U1@X.com#vless" {
		t.Errorf("filter = %+v", f)
	}
}

func TestQueryRPCValidationAndErrors(t *testing.T) {
	store := newMemStore()
	store.summary = Summary{RequestCount: 7, UniqueDomains: 3, UniqueRootDomains: 2, UniqueAccounts: 2, ActiveNodes: 1}
	srv := testServer(t, testConfig(t, nil), store)
	ctx := context.Background()
	q := queryClient(srv, bearer(testQueryToken))

	resp, err := q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: filterOf(nil)}))
	if err != nil {
		t.Fatal(err)
	}
	if m := resp.Msg; m.GetRequestCount() != 7 || m.GetUniqueDomains() != 3 || m.GetUniqueRootDomains() != 2 ||
		m.GetUniqueAccounts() != 2 || m.GetActiveNodes() != 1 {
		t.Fatalf("summary = %v", m)
	}

	_, err = q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{}))
	requireCode(t, err, connect.CodeInvalidArgument)
	_, err = q.GetTimeSeries(ctx, connect.NewRequest(&accessv1.GetTimeSeriesRequest{Filter: filterOf(nil), Timezone: "Mars/Base"}))
	requireCode(t, err, connect.CodeInvalidArgument)
	_, err = q.GetTimeSeries(ctx, connect.NewRequest(&accessv1.GetTimeSeriesRequest{Filter: filterOf(nil), Timezone: "Local"}))
	requireCode(t, err, connect.CodeInvalidArgument)
	_, err = q.GetTimeSeries(ctx, connect.NewRequest(&accessv1.GetTimeSeriesRequest{Filter: filterOf(nil), Bucket: 99}))
	requireCode(t, err, connect.CodeInvalidArgument)
	_, err = q.ListTopDomains(ctx, connect.NewRequest(&accessv1.ListTopDomainsRequest{Filter: filterOf(nil), GroupBy: 99}))
	requireCode(t, err, connect.CodeInvalidArgument)
	for _, limit := range []int32{-1, 101} {
		_, err = q.ListTopDomains(ctx, connect.NewRequest(&accessv1.ListTopDomainsRequest{Filter: filterOf(nil), Limit: limit}))
		requireCode(t, err, connect.CodeInvalidArgument)
		_, err = q.ListTopAccounts(ctx, connect.NewRequest(&accessv1.ListTopAccountsRequest{Filter: filterOf(nil), Limit: limit}))
		requireCode(t, err, connect.CodeInvalidArgument)
		_, err = q.ListTopNodes(ctx, connect.NewRequest(&accessv1.ListTopNodesRequest{Filter: filterOf(nil), Limit: limit}))
		requireCode(t, err, connect.CodeInvalidArgument)
	}
	for _, limit := range []int32{0, 1, 100} {
		if _, err = q.ListTopNodes(ctx, connect.NewRequest(&accessv1.ListTopNodesRequest{Filter: filterOf(nil), Limit: limit})); err != nil {
			t.Fatalf("limit %d: %v", limit, err)
		}
	}

	// Storage errors map to Unavailable / DeadlineExceeded without leaking details.
	store.err = errors.New("dial tcp 10.1.2.3:9000: secret-host refused")
	_, err = q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: filterOf(nil)}))
	requireCode(t, err, connect.CodeUnavailable)
	if got := err.Error(); strings.Contains(got, "secret-host") || strings.Contains(got, "10.1.2.3") {
		t.Fatalf("leaked storage detail: %v", got)
	}
	store.err = ErrQueryTimeout
	_, err = q.GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{Filter: filterOf(nil)}))
	requireCode(t, err, connect.CodeDeadlineExceeded)
	store.err = context.DeadlineExceeded
	_, err = q.ListTopAccounts(ctx, connect.NewRequest(&accessv1.ListTopAccountsRequest{Filter: filterOf(nil)}))
	requireCode(t, err, connect.CodeDeadlineExceeded)
}

func TestBucketStarts(t *testing.T) {
	kolkata, _ := time.LoadLocation("Asia/Kolkata")
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	newYork, _ := time.LoadLocation("America/New_York")

	// UTC hours: the first bucket is the one containing `from`, empty ones included.
	got := BucketStarts(time.Date(2026, 12, 2, 15, 45, 0, 0, time.UTC), time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC), BucketHour, time.UTC)
	if len(got) != 3 || !got[0].Equal(time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)) {
		t.Fatalf("utc hours = %v", got)
	}
	// Kolkata is UTC+5:30: local whole hours fall on :30 UTC.
	got = BucketStarts(time.Date(2026, 12, 2, 15, 45, 0, 0, time.UTC), time.Date(2026, 12, 2, 17, 30, 0, 0, time.UTC), BucketHour, kolkata)
	if len(got) != 2 || !got[0].Equal(time.Date(2026, 12, 2, 15, 30, 0, 0, time.UTC)) || !got[1].Equal(time.Date(2026, 12, 2, 16, 30, 0, 0, time.UTC)) {
		t.Fatalf("kolkata hours = %v", got)
	}
	// Shanghai days.
	got = BucketStarts(time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 17, 0, 0, 0, time.UTC), BucketDay, shanghai)
	if len(got) != 2 || !got[0].Equal(time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)) || !got[1].Equal(time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)) {
		t.Fatalf("shanghai days = %v", got)
	}
	// A DST day in New York has 23 hours (2026-03-08).
	from := time.Date(2026, 3, 8, 0, 0, 0, 0, newYork)
	days := BucketStarts(from, time.Date(2026, 3, 10, 0, 0, 0, 0, newYork), BucketDay, newYork)
	if len(days) != 2 || days[1].Sub(days[0]) != 23*time.Hour {
		t.Fatalf("new york days = %v", days)
	}
	hours := BucketStarts(from, time.Date(2026, 3, 9, 0, 0, 0, 0, newYork), BucketHour, newYork)
	if len(hours) != 23 {
		t.Fatalf("hours on the DST day = %d, want 23", len(hours))
	}
}
