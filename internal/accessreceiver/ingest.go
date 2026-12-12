package accessreceiver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
)

const maxDeliveryIDLength = 128

// IngestResult is the outcome of one acknowledged delivery.
type IngestResult struct {
	// Duplicate is true when the delivery id had already been applied.
	Duplicate bool
	// Accepted is the number of events stored for the delivery.
	Accepted uint64
	// Skipped counts skipped lines by reason (nil for duplicates).
	Skipped map[string]uint64
}

// Ingestor applies deliveries. It is the single implementation behind both the
// Connect IngestLokiPush handler and the Loki JSON webhook.
type Ingestor struct {
	store   Store
	cfg     Settings
	loc     *time.Location
	metrics *Metrics
	locks   keyedMutex
}

// NewIngestor builds an Ingestor. Settings must already be validated.
func NewIngestor(store Store, cfg Settings, loc *time.Location, metrics *Metrics) *Ingestor {
	return &Ingestor{store: store, cfg: cfg, loc: loc, metrics: metrics}
}

// ValidateDeliveryID checks the Idempotency-Key value.
func ValidateDeliveryID(id string) error {
	if id == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("Idempotency-Key header is required"))
	}
	if len(id) > maxDeliveryIDLength {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("Idempotency-Key is too long"))
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] >= 0x7f {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("Idempotency-Key must be printable ASCII without spaces"))
		}
	}
	return nil
}

// Ingest validates, de-duplicates and stores one delivery. Errors are
// *connect.Error values with the codes documented in the proto.
func (in *Ingestor) Ingest(ctx context.Context, deliveryID string, batch Batch) (IngestResult, error) {
	res, err := in.ingest(ctx, deliveryID, batch)
	in.metrics.observeIngest(res, err)
	return res, err
}

func (in *Ingestor) ingest(ctx context.Context, deliveryID string, batch Batch) (IngestResult, error) {
	if err := ValidateDeliveryID(deliveryID); err != nil {
		return IngestResult{}, err
	}
	nodes, err := in.validateBatch(batch)
	if err != nil {
		return IngestResult{}, err
	}
	hash := batch.Hash()
	events, skipped := in.buildEvents(deliveryID, batch, nodes)

	ctx, cancel := context.WithTimeout(ctx, in.cfg.ClickHouse.WriteTimeout)
	defer cancel()

	unlock := in.locks.lock(deliveryID)
	defer unlock()

	recs, err := in.store.Deliveries(ctx, deliveryID)
	if err != nil {
		return IngestResult{}, unavailable("lookup delivery", err)
	}
	if res, done, err := decide(recs, hash); done || err != nil {
		return res, err
	}

	if len(recs) == 0 {
		if err := in.store.RecordDelivery(ctx, Delivery{ID: deliveryID, PayloadHash: hash, Status: DeliveryPending}); err != nil {
			return IngestResult{}, unavailable("record pending delivery", err)
		}
		// Another receiver may have claimed the id with a different payload
		// concurrently. The record inserted first (the store's insertion
		// order, which is assigned atomically) owns the id, so of two racers
		// the later one is guaranteed to see the earlier record here and to
		// stop before writing any event.
		recs, err = in.store.Deliveries(ctx, deliveryID)
		if err != nil {
			return IngestResult{}, unavailable("re-read delivery", err)
		}
		if res, done, err := decide(recs, hash); done || err != nil {
			return res, err
		}
	}

	if len(events) > 0 {
		if err := in.store.InsertEvents(ctx, events); err != nil {
			return IngestResult{}, unavailable("insert events", err)
		}
	}
	commit := Delivery{ID: deliveryID, PayloadHash: hash, Status: DeliveryCommitted, EventCount: uint32(len(events))} //nolint:gosec
	if err := in.store.RecordDelivery(ctx, commit); err != nil {
		return IngestResult{}, unavailable("commit delivery", err)
	}
	return IngestResult{Accepted: uint64(len(events)), Skipped: skipped}, nil
}

// decide interprets the existing records of a delivery id for a payload hash.
// done is true when the delivery needs no further work.
func decide(recs []Delivery, hash string) (res IngestResult, done bool, err error) {
	if len(recs) == 0 {
		return IngestResult{}, false, nil
	}
	if recs[0].PayloadHash != hash {
		return IngestResult{}, false, connect.NewError(connect.CodeAlreadyExists,
			errors.New("Idempotency-Key was already used with a different payload"))
	}
	for _, r := range recs {
		if r.Status == DeliveryCommitted && r.PayloadHash == hash {
			return IngestResult{Duplicate: true, Accepted: uint64(r.EventCount)}, true, nil
		}
	}
	return IngestResult{}, false, nil
}

func unavailable(op string, err error) error {
	// Neither the log nor the response carries the underlying error: it can
	// hold database details. Only the operation and a fixed category remain.
	slog.Warn("access ingest storage failure", "op", op, "kind", errorKind(err))
	return connect.NewError(connect.CodeUnavailable, errors.New("storage temporarily unavailable"))
}

// validateBatch enforces limits and the envelope, and resolves each stream's
// node id.
func (in *Ingestor) validateBatch(b Batch) ([]string, error) {
	if len(b.Streams) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("streams must not be empty"))
	}
	if len(b.Streams) > in.cfg.MaxStreams {
		return nil, connect.NewError(connect.CodeResourceExhausted,
			fmt.Errorf("too many streams (max %d)", in.cfg.MaxStreams))
	}
	if n := b.EntryCount(); n == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("batch has no entries"))
	} else if n > in.cfg.MaxEntries {
		return nil, connect.NewError(connect.CodeResourceExhausted,
			fmt.Errorf("too many entries (max %d)", in.cfg.MaxEntries))
	}
	nodes := make([]string, len(b.Streams))
	for i, s := range b.Streams {
		node, err := in.resolveNode(s)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("stream %d: %w", i, err))
		}
		nodes[i] = node
	}
	return nodes, nil
}

func (in *Ingestor) resolveNode(s Stream) (string, error) {
	label := in.cfg.Node.Label
	value, ok := s.Label(label)
	if !ok || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("missing node label %q", label)
	}
	id, ok := in.cfg.Node.Map[value]
	if !ok {
		return "", fmt.Errorf("unknown node %q", truncate(value, maxNodeIDLength))
	}
	return id, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// buildEvents parses every entry. EventSeq is the flat entry index, so it
// stays stable however the parse rules evolve.
func (in *Ingestor) buildEvents(deliveryID string, b Batch, nodes []string) ([]Event, map[string]uint64) {
	var events []Event
	skipped := map[string]uint64{}
	var seq uint32
	for si, s := range b.Streams {
		for _, e := range s.Entries {
			cur := seq
			seq++
			if len(e.Line) > in.cfg.MaxLineBytes {
				skipped[SkipOversizeLine]++
				continue
			}
			p, reason := ParseStreamLine(s, e.Line, in.loc)
			if reason != "" {
				skipped[reason]++
				continue
			}
			events = append(events, Event{
				NodeID:       nodes[si],
				BackendEmail: p.BackendEmail,
				Account:      p.Account,
				Domain:       p.Domain,
				RootDomain:   p.RootDomain,
				EventTime:    p.EventTime,
				LokiTime:     time.Unix(0, e.TimeNano).UTC(),
				DeliveryID:   deliveryID,
				EventSeq:     cur,
			})
		}
	}
	return events, skipped
}

// checkLokiTime converts seconds and nanoseconds to Unix nanoseconds. It
// accepts exactly the range the JSON webhook accepts: 0 up to math.MaxInt64
// nanoseconds, judged on seconds and the remainder together.
func checkLokiTime(sec int64, nanos int32) (int64, bool) {
	const (
		perSecond = int64(time.Second)
		maxSec    = math.MaxInt64 / perSecond
		maxNanos  = math.MaxInt64 % perSecond // the remainder allowed in the last second
	)
	if sec < 0 || sec > maxSec || nanos < 0 || nanos >= int32(perSecond) {
		return 0, false
	}
	if sec == maxSec && int64(nanos) > maxNanos {
		return 0, false
	}
	return sec*perSecond + int64(nanos), true
}

// keyedMutex serializes work per delivery id inside one process.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

// errorKind reduces a storage error to a fixed, non-sensitive category for logs.
func errorKind(err error) string {
	switch {
	case errors.Is(err, ErrQueryTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "storage_error"
	}
}
