package accessreceiver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	accessv1 "github.com/icebase/mu/proto/access/v1"
)

// Query limits.
const (
	MaxQueryWindow   = 31 * 24 * time.Hour
	MaxFilterValues  = 50
	DefaultTopLimit  = 20
	MaxTopLimit      = 100
	maxBackendEmail  = 320
	secondsPerHour   = 3600
	filterNodeIDSize = maxNodeIDLength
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
	switch {
	case errors.Is(err, ErrQueryTimeout), errors.Is(err, context.DeadlineExceeded):
		slog.Warn("access query timed out", "rpc", rpc)
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("query timed out"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("request canceled"))
	default:
		slog.Warn("access query storage failure", "rpc", rpc, "error", err)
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
	got, err := run(ctx, h, "GetTimeSeries", func(ctx context.Context) ([]TimeBucket, error) {
		return h.store.TimeSeries(ctx, f, bucket, loc)
	})
	if err != nil {
		return nil, err
	}
	counts := make(map[int64]uint64, len(got))
	for _, b := range got {
		counts[b.Start.Unix()] += b.Count
	}
	starts := BucketStarts(f.From, f.To, bucket, loc)
	items := make([]*accessv1.TimeSeriesItem, 0, len(starts))
	for _, s := range starts {
		items = append(items, &accessv1.TimeSeriesItem{
			BucketStart:  timestamppb.New(s),
			RequestCount: counts[s.Unix()],
		})
	}
	return connect.NewResponse(&accessv1.GetTimeSeriesResponse{Bucket: protoBucket, Timezone: tzName, Items: items}), nil
}

// ListTopDomains implements the RPC.
func (h *QueryHandler) ListTopDomains(
	ctx context.Context, req *connect.Request[accessv1.ListTopDomainsRequest],
) (*connect.Response[accessv1.ListTopDomainsResponse], error) {

	f, err := parseFilter(req.Msg.GetFilter())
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
	limit, err := parseLimit(req.Msg.GetLimit())
	if err != nil {
		return nil, err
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

	f, err := parseFilter(req.Msg.GetFilter())
	if err != nil {
		return nil, err
	}
	limit, err := parseLimit(req.Msg.GetLimit())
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

	f, err := parseFilter(req.Msg.GetFilter())
	if err != nil {
		return nil, err
	}
	limit, err := parseLimit(req.Msg.GetLimit())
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
		if f.RootDomain, _, err = NormalizeDomain(v); err != nil {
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
		return v, v != "" && len(v) <= filterNodeIDSize
	}, "filter.node_ids")
}

func parseAccounts(in []string) ([]string, error) {
	if len(in) > MaxFilterValues {
		return nil, invalid("filter.accounts has more than %d values", MaxFilterValues)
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
func BucketStarts(from, to time.Time, bucket Bucket, loc *time.Location) []time.Time {
	var starts []time.Time
	cur := TruncateBucket(from, bucket, loc)
	for cur.Before(to) {
		starts = append(starts, cur)
		cur = nextBucket(cur, bucket, loc)
	}
	return starts
}

// TruncateBucket returns the start of the bucket containing t. Hour buckets
// start on local whole hours (which are half hours in UTC for zones such as
// Asia/Kolkata); day buckets start at local midnight.
func TruncateBucket(t time.Time, bucket Bucket, loc *time.Location) time.Time {
	if bucket == BucketDay {
		y, m, d := t.In(loc).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}
	_, offset := t.In(loc).Zone()
	local := t.Unix() + int64(offset)
	local -= ((local % secondsPerHour) + secondsPerHour) % secondsPerHour
	return time.Unix(local-int64(offset), 0).In(loc)
}

func nextBucket(cur time.Time, bucket Bucket, loc *time.Location) time.Time {
	if bucket == BucketDay {
		y, m, d := cur.In(loc).Date()
		return time.Date(y, m, d+1, 0, 0, 0, 0, loc)
	}
	return cur.Add(time.Hour)
}
