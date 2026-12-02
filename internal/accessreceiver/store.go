package accessreceiver

import (
	"context"
	"errors"
	"time"
)

// ErrStoreUnavailable wraps transient storage failures (connection errors,
// ClickHouse errors, write timeouts). Callers map it to Unavailable.
var ErrStoreUnavailable = errors.New("storage unavailable")

// ErrQueryTimeout marks a statistics query that exceeded its time budget.
var ErrQueryTimeout = errors.New("query timeout")

// Filter is the validated, normalized common query filter.
type Filter struct {
	From, To     time.Time
	NodeIDs      []string
	Accounts     []string
	BackendEmail string
	Domain       string
	RootDomain   string
}

// Summary holds the GetSummary counts.
type Summary struct {
	RequestCount      uint64
	UniqueDomains     uint64
	UniqueRootDomains uint64
	UniqueAccounts    uint64
	ActiveNodes       uint64
}

// TimeBucket is a time series bucket as returned by storage: the bucket start
// and its count. Buckets without data are absent.
type TimeBucket struct {
	Start time.Time
	Count uint64
}

// Bucket granularity.
type Bucket int

// Bucket values.
const (
	BucketHour Bucket = iota
	BucketDay
)

// DomainGroup selects the domain ranking key.
type DomainGroup int

// DomainGroup values.
const (
	GroupRootDomain DomainGroup = iota
	GroupHost
)

// Ranked is one ranking row.
type Ranked struct {
	Key   string
	Count uint64
}

// Store is the persistence port. Implementations must make every method safe
// for concurrent use.
type Store interface {
	// Deliveries returns every record of a delivery id, oldest first (ties
	// broken by payload hash).
	Deliveries(ctx context.Context, id string) ([]Delivery, error)
	// RecordDelivery appends a delivery record.
	RecordDelivery(ctx context.Context, d Delivery) error
	// InsertEvents durably stores the events as one insert. It may be repeated
	// for the same (delivery id, event seq); queries count such rows once.
	InsertEvents(ctx context.Context, events []Event) error

	Summary(ctx context.Context, f Filter) (Summary, error)
	// TimeSeries returns non-empty buckets in loc.
	TimeSeries(ctx context.Context, f Filter, bucket Bucket, loc *time.Location) ([]TimeBucket, error)
	TopDomains(ctx context.Context, f Filter, group DomainGroup, limit int) ([]Ranked, error)
	TopAccounts(ctx context.Context, f Filter, limit int) ([]Ranked, error)
	TopNodes(ctx context.Context, f Filter, limit int) ([]Ranked, error)

	// Ping checks storage health (used for readiness).
	Ping(ctx context.Context) error
	Close() error
}
