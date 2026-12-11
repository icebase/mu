package accessreceiver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	accessv1 "github.com/icebase/mu/proto/access/v1"
)

// Query limits.
const (
	MaxQueryWindow  = 31 * 24 * time.Hour
	MaxFilterValues = 50
	// MaxAccountValues bounds filter.accounts. It is higher than MaxFilterValues
	// so that one user with several orders can query V2Ray and Trojan account
	// identifiers together.
	MaxAccountValues = 100
	DefaultTopLimit  = 20
	MaxTopLimit      = 100
	maxBackendEmail  = 320
)

// QueryHandler implements V2FlyAccessQueryService.
type QueryHandler struct {
	store   Store
	timeout time.Duration
	metrics *Metrics
}

// NewQueryHandler builds the query handler. timeout bounds each query.
func NewQueryHandler(store Store, timeout time.Duration, metrics *Metrics) *QueryHandler {
	return &QueryHandler{store: store, timeout: timeout, metrics: metrics}
}

// run executes fn under the query deadline, records metrics and maps storage
// errors to Connect codes.
func run[T any](ctx context.Context, h *QueryHandler, rpc string, fn func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	start := time.Now()
	out, err := fn(ctx)
	if err != nil {
		err = mapQueryError(rpc, err)
	}
	h.metrics.observeQuery(rpc, time.Since(start).Seconds(), err)
	return out, err
}

func mapQueryError(rpc string, err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	// Only the rpc name and a fixed category are logged: the storage error can
	// carry database details.
	kind := errorKind(err)
	switch kind {
	case "timeout":
		slog.Warn("access query failed", "rpc", rpc, "kind", kind)
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("query timed out"))
	case "canceled":
		return connect.NewError(connect.CodeCanceled, errors.New("request canceled"))
	default:
		slog.Warn("access query failed", "rpc", rpc, "kind", kind)
		return connect.NewError(connect.CodeUnavailable, errors.New("storage temporarily unavailable"))
	}
}

func invalid(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

// GetSummary implements the RPC.
func (h *QueryHandler) GetSummary(
	ctx context.Context, req *connect.Request[accessv1.GetSummaryRequest],
) (*connect.Response[accessv1.GetSummaryResponse], error) {

	f, err := parseFilter(req.Msg.GetFilter())
	if err != nil {
		return nil, err
	}
	s, err := run(ctx, h, "GetSummary", func(ctx context.Context) (Summary, error) { return h.store.Summary(ctx, f) })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&accessv1.GetSummaryResponse{
		RequestCount:      s.RequestCount,
		UniqueDomains:     s.UniqueDomains,
		UniqueRootDomains: s.UniqueRootDomains,
		UniqueAccounts:    s.UniqueAccounts,
		ActiveNodes:       s.ActiveNodes,
	}), nil
}

// GetTimeSeries implements the RPC.
func (h *QueryHandler) GetTimeSeries(
	ctx context.Context, req *connect.Request[accessv1.GetTimeSeriesRequest],
) (*connect.Response[accessv1.GetTimeSeriesResponse], error) {

	f, err := parseFilter(req.Msg.GetFilter())
	if err != nil {
		return nil, err
	}
	bucket, protoBucket, err := parseBucket(req.Msg.GetBucket())
	if err != nil {
		return nil, err
	}
	tzName, loc, err := parseTimezone(req.Msg.GetTimezone())
	if err != nil {
		return nil, err
	}
	minutes, err := run(ctx, h, "GetTimeSeries", func(ctx context.Context) ([]TimeBucket, error) {
		return h.store.MinuteCounts(ctx, f)
	})
	if err != nil {
		return nil, err
	}
	// The same boundaries both fill the empty buckets and fold the minute
	// counts, so every row lands in exactly one listed bucket.
	starts := BucketStarts(f.From, f.To, bucket, loc)
	counts := FoldMinutes(starts, minutes)
	items := make([]*accessv1.TimeSeriesItem, 0, len(starts))
	for i, start := range starts {
		items = append(items, &accessv1.TimeSeriesItem{BucketStart: timestamppb.New(start), RequestCount: counts[i]})
	}
	return connect.NewResponse(&accessv1.GetTimeSeriesResponse{Bucket: protoBucket, Timezone: tzName, Items: items}), nil
}

// ListTopDomains implements the RPC.
func (h *QueryHandler) ListTopDomains(
	ctx context.Context, req *connect.Request[accessv1.ListTopDomainsRequest],
) (*connect.Response[accessv1.ListTopDomainsResponse], error) {

	f, limit, err := parseTop(req.Msg.GetFilter(), req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	var group DomainGroup
	var protoGroup accessv1.DomainGroupBy
	switch req.Msg.GetGroupBy() {
	case accessv1.DomainGroupBy_DOMAIN_GROUP_BY_UNSPECIFIED, accessv1.DomainGroupBy_DOMAIN_GROUP_BY_ROOT_DOMAIN:
		group, protoGroup = GroupRootDomain, accessv1.DomainGroupBy_DOMAIN_GROUP_BY_ROOT_DOMAIN
	case accessv1.DomainGroupBy_DOMAIN_GROUP_BY_HOST:
		group, protoGroup = GroupHost, accessv1.DomainGroupBy_DOMAIN_GROUP_BY_HOST
	default:
		return nil, invalid("unknown group_by")
	}
	rows, err := run(ctx, h, "ListTopDomains", func(ctx context.Context) ([]Ranked, error) {
		return h.store.TopDomains(ctx, f, group, limit)
	})
	if err != nil {
		return nil, err
	}
	items := make([]*accessv1.TopDomainItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, &accessv1.TopDomainItem{Domain: r.Key, RequestCount: r.Count})
	}
	return connect.NewResponse(&accessv1.ListTopDomainsResponse{GroupBy: protoGroup, Items: items}), nil
}

// ListTopAccounts implements the RPC.
func (h *QueryHandler) ListTopAccounts(
	ctx context.Context, req *connect.Request[accessv1.ListTopAccountsRequest],
) (*connect.Response[accessv1.ListTopAccountsResponse], error) {

	f, limit, err := parseTop(req.Msg.GetFilter(), req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	rows, err := run(ctx, h, "ListTopAccounts", func(ctx context.Context) ([]Ranked, error) {
		return h.store.TopAccounts(ctx, f, limit)
	})
	if err != nil {
		return nil, err
	}
	items := make([]*accessv1.TopAccountItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, &accessv1.TopAccountItem{Account: r.Key, RequestCount: r.Count})
	}
	return connect.NewResponse(&accessv1.ListTopAccountsResponse{Items: items}), nil
}

// ListTopNodes implements the RPC.
func (h *QueryHandler) ListTopNodes(
	ctx context.Context, req *connect.Request[accessv1.ListTopNodesRequest],
) (*connect.Response[accessv1.ListTopNodesResponse], error) {

	f, limit, err := parseTop(req.Msg.GetFilter(), req.Msg.GetLimit())
	if err != nil {
		return nil, err
	}
	rows, err := run(ctx, h, "ListTopNodes", func(ctx context.Context) ([]Ranked, error) {
		return h.store.TopNodes(ctx, f, limit)
	})
	if err != nil {
		return nil, err
	}
	items := make([]*accessv1.TopNodeItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, &accessv1.TopNodeItem{NodeId: r.Key, RequestCount: r.Count})
	}
	return connect.NewResponse(&accessv1.ListTopNodesResponse{Items: items}), nil
}

// parseTop validates what the three ranking RPCs share: the filter and limit.
func parseTop(filter *accessv1.AccessFilter, limit int32) (Filter, int, error) {
	f, err := parseFilter(filter)
	if err != nil {
		return Filter{}, 0, err
	}
	n, err := parseLimit(limit)
	if err != nil {
		return Filter{}, 0, err
	}
	return f, n, nil
}

func parseLimit(limit int32) (int, error) {
	switch {
	case limit == 0:
		return DefaultTopLimit, nil
	case limit < 1 || limit > MaxTopLimit:
		return 0, invalid("limit must be between 1 and %d", MaxTopLimit)
	}
	return int(limit), nil
}

func parseBucket(b accessv1.Bucket) (Bucket, accessv1.Bucket, error) {
	switch b {
	case accessv1.Bucket_BUCKET_UNSPECIFIED, accessv1.Bucket_BUCKET_HOUR:
		return BucketHour, accessv1.Bucket_BUCKET_HOUR, nil
	case accessv1.Bucket_BUCKET_DAY:
		return BucketDay, accessv1.Bucket_BUCKET_DAY, nil
	default:
		return 0, 0, invalid("unknown bucket")
	}
}

func parseTimezone(name string) (string, *time.Location, error) {
	if name == "" {
		name = "UTC"
	}
	if name == "Local" || len(name) > 64 {
		return "", nil, invalid("invalid timezone")
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return "", nil, invalid("invalid timezone")
	}
	return name, loc, nil
}

// parseFilter validates and normalizes the shared filter.
func parseFilter(in *accessv1.AccessFilter) (Filter, error) {
	if in == nil || in.GetFrom() == nil || in.GetTo() == nil {
		return Filter{}, invalid("filter.from and filter.to are required")
	}
	if err := in.GetFrom().CheckValid(); err != nil {
		return Filter{}, invalid("filter.from is invalid")
	}
	if err := in.GetTo().CheckValid(); err != nil {
		return Filter{}, invalid("filter.to is invalid")
	}
	f := Filter{From: in.GetFrom().AsTime(), To: in.GetTo().AsTime()}
	if !f.From.Before(f.To) {
		return Filter{}, invalid("filter.from must be before filter.to")
	}
	if f.To.Sub(f.From) > MaxQueryWindow {
		return Filter{}, invalid("the query window must not exceed 31 days")
	}

	var err error
	if f.NodeIDs, err = parseNodeIDs(in.GetNodeIds()); err != nil {
		return Filter{}, err
	}
	if f.Accounts, err = parseAccounts(in.GetAccounts()); err != nil {
		return Filter{}, err
	}
	if v := in.GetBackendEmail(); v != "" {
		if len(v) > maxBackendEmail {
			return Filter{}, invalid("filter.backend_email is too long")
		}
		f.BackendEmail = v
	}
	if v := in.GetDomain(); v != "" {
		if f.Domain, _, err = NormalizeDomain(v); err != nil {
			return Filter{}, invalid("filter.domain is not a valid hostname")
		}
	}
	if v := in.GetRootDomain(); v != "" {
		// The stored root_domain is the eTLD+1, so a subdomain is reduced the
		// same way (www.google.com -> google.com).
		if _, f.RootDomain, err = NormalizeDomain(v); err != nil {
			return Filter{}, invalid("filter.root_domain is not a valid hostname")
		}
	}
	return f, nil
}

func parseNodeIDs(in []string) ([]string, error) {
	if len(in) > MaxFilterValues {
		return nil, invalid("filter.node_ids has more than %d values", MaxFilterValues)
	}
	return dedupe(in, func(v string) (string, bool) {
		return v, validNodeID(v) // the same rule that node ids are stored with
	}, "filter.node_ids")
}

func parseAccounts(in []string) ([]string, error) {
	if len(in) > MaxAccountValues {
		return nil, invalid("filter.accounts has more than %d values", MaxAccountValues)
	}
	return dedupe(in, func(v string) (string, bool) {
		n := NormalizeAccount(v)
		return n, n != "" && len(n) <= maxBackendEmail
	}, "filter.accounts")
}

func dedupe(in []string, norm func(string) (string, bool), field string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		n, ok := norm(v)
		if !ok {
			return nil, invalid("%s contains an invalid value", field)
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out, nil
}

// BucketStarts lists every bucket start covering [from, to) in loc, ascending.
//
// Hour buckets start at local whole hours and also at every UTC-offset change,
// so a half-hour DST shift (Australia/Lord_Howe) yields a short bucket and then
// the next local whole hour instead of drifting off the hour. Day buckets start
// at each change of the local date, which is local midnight (or the first
// instant of the day when midnight does not exist).
func BucketStarts(from, to time.Time, bucket Bucket, loc *time.Location) []time.Time {
	var starts []time.Time
	cur := TruncateBucket(from, bucket, loc)
	for cur.Before(to) {
		starts = append(starts, cur)
		cur = nextBucket(cur, bucket, loc)
	}
	return starts
}

// TruncateBucket returns the start of the bucket containing t.
func TruncateBucket(t time.Time, bucket Bucket, loc *time.Location) time.Time {
	t = t.Truncate(time.Minute)
	for i := 0; i < maxBoundaryScan; i++ {
		if isBoundary(t, bucket, loc) {
			return t.In(loc)
		}
		t = t.Add(-time.Minute)
	}
	return t.In(loc)
}

func nextBucket(cur time.Time, bucket Bucket, loc *time.Location) time.Time {
	t := cur.Add(time.Minute)
	for i := 0; i < maxBoundaryScan; i++ {
		if isBoundary(t, bucket, loc) {
			return t.In(loc)
		}
		t = t.Add(time.Minute)
	}
	return t.In(loc)
}

// maxBoundaryScan bounds the minute-by-minute search for a bucket boundary (a
// day plus a margin for the longest historical gaps).
const maxBoundaryScan = 3 * 24 * 60

// isBoundary reports whether the minute-aligned instant t starts a bucket.
func isBoundary(t time.Time, bucket Bucket, loc *time.Location) bool {
	local, prev := t.In(loc), t.Add(-time.Minute).In(loc)
	if bucket == BucketDay {
		y, m, d := local.Date()
		py, pm, pd := prev.Date()
		return y != py || m != pm || d != pd
	}
	_, off := local.Zone()
	_, prevOff := prev.Zone()
	return local.Minute() == 0 || off != prevOff
}

// FoldMinutes adds each minute count to the bucket that contains it. starts
// must be ascending; minutes before the first start are ignored.
func FoldMinutes(starts []time.Time, minutes []TimeBucket) []uint64 {
	out := make([]uint64, len(starts))
	for _, m := range minutes {
		// The last start <= m.Start.
		i := sort.Search(len(starts), func(i int) bool { return starts[i].After(m.Start) }) - 1
		if i >= 0 {
			out[i] += m.Count
		}
	}
	return out
}
