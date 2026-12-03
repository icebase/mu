package accessreceiver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	clickhousesql "github.com/icebase/mu/sql/clickhouse"
)

const (
	eventsTable     = "v2fly_access_events"
	deliveriesTable = "v2fly_access_deliveries"
	// uniqEvents counts an event once however many physical rows a retry left.
	uniqEvents = "uniqExact(delivery_id, event_seq)"
	// clickhouseTimeoutCode is TIMEOUT_EXCEEDED.
	clickhouseTimeoutCode = 159
)

// ClickHouseStore is the ClickHouse implementation of Store.
type ClickHouseStore struct {
	conn         driver.Conn
	queryTimeout time.Duration
}

// OpenClickHouse connects to ClickHouse and, when configured, applies the
// schema.
func OpenClickHouse(ctx context.Context, cfg ClickHouseSettings) (*ClickHouseStore, error) {
	opts := &clickhouse.Options{
		Addr: cfg.Addr,
		Auth: clickhouse.Auth{
			Database: cfg.Database,
			Username: cfg.Username,
			Password: os.Getenv(cfg.PasswordEnv),
		},
		DialTimeout:  cfg.DialTimeout,
		MaxOpenConns: cfg.MaxOpenConns,
		Compression:  &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
	}
	if cfg.Username == "" {
		opts.Auth.Username = "default"
	}
	if cfg.Secure {
		opts.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("open clickhouse: %w", err)
	}
	s := &ClickHouseStore{conn: conn, queryTimeout: cfg.QueryTimeout}
	pingCtx, cancel := context.WithTimeout(ctx, cfg.DialTimeout)
	defer cancel()
	if err := conn.Ping(pingCtx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ping clickhouse: %w", err)
	}
	if cfg.AutoCreateSchema {
		if err := s.EnsureSchema(ctx, cfg.EventRetentionDays, cfg.DeliveryRetentionDays); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	if err := s.checkSchema(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

// NewClickHouseStore wraps an existing connection (used by tests).
func NewClickHouseStore(conn driver.Conn, queryTimeout time.Duration) *ClickHouseStore {
	return &ClickHouseStore{conn: conn, queryTimeout: queryTimeout}
}

// RenderSchema substitutes the retention placeholders of the DDL template and
// splits it into statements.
func RenderSchema(eventDays, deliveryDays int) []string {
	ddl := strings.NewReplacer(
		"${EVENT_RETENTION_DAYS}", strconv.Itoa(eventDays),
		"${DELIVERY_RETENTION_DAYS}", strconv.Itoa(deliveryDays),
	).Replace(clickhousesql.Schema)
	var kept []string
	for _, line := range strings.Split(ddl, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		kept = append(kept, line)
	}
	var stmts []string
	for _, s := range strings.Split(strings.Join(kept, "\n"), ";") {
		if s = strings.TrimSpace(s); s != "" {
			stmts = append(stmts, s)
		}
	}
	return stmts
}

// EnsureSchema creates the tables if they do not exist.
func (s *ClickHouseStore) EnsureSchema(ctx context.Context, eventDays, deliveryDays int) error {
	for _, stmt := range RenderSchema(eventDays, deliveryDays) {
		if err := s.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("apply schema: %w", err)
		}
	}
	return nil
}

// checkSchema verifies the tables exist and that the deliveries table keeps its
// insertion order (_block_number), which the idempotency claim relies on.
func (s *ClickHouseStore) checkSchema(ctx context.Context) error {
	for _, q := range []string{
		"SELECT delivery_id, payload_hash, status, event_count, _block_number FROM " + deliveriesTable + " LIMIT 0",
		"SELECT event_time, node_id, account, domain, root_domain, delivery_id, event_seq FROM " + eventsTable + " LIMIT 0",
	} {
		rows, err := s.conn.Query(ctx, q)
		if err != nil {
			return fmt.Errorf("clickhouse schema check failed (apply sql/clickhouse/v2fly_access.sql; "+
				"the deliveries table needs enable_block_number_column=1): %w", err)
		}
		_ = rows.Close()
	}
	return s.checkBlockNumbers(ctx)
}

// checkBlockNumbers rejects a deliveries table that does not persist
// _block_number. Without the setting the virtual column is derived from part
// names and is lost when parts merge, which would break the first-writer claim.
func (s *ClickHouseStore) checkBlockNumbers(ctx context.Context) error {
	var engine string
	if err := s.conn.QueryRow(ctx,
		"SELECT engine_full FROM system.tables WHERE database = currentDatabase() AND name = ?",
		deliveriesTable).Scan(&engine); err != nil {
		return fmt.Errorf("clickhouse schema check failed: read %s table definition: %w", deliveriesTable, err)
	}
	if strings.Contains(engine, "enable_block_number_column = 1") {
		return nil
	}
	if !strings.Contains(engine, "enable_block_number_column") { // server-wide MergeTree default
		var def string
		err := s.conn.QueryRow(ctx,
			"SELECT value FROM system.merge_tree_settings WHERE name = 'enable_block_number_column'").Scan(&def)
		if err == nil && def == "1" {
			return nil
		}
	}
	return fmt.Errorf("clickhouse schema check failed: table %s must be created with "+
		"SETTINGS enable_block_number_column = 1 (see sql/clickhouse/v2fly_access.sql): the idempotency "+
		"claim relies on persisted insertion order", deliveriesTable)
}

func wrapErr(op string, err error) error {
	var ex *clickhouse.Exception
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ex) && ex.Code == clickhouseTimeoutCode) {
		return fmt.Errorf("%w: %s: %w", ErrQueryTimeout, op, err)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", op, err)
	}
	return fmt.Errorf("%w: %s: %w", ErrStoreUnavailable, op, err)
}

// Deliveries implements Store.
func (s *ClickHouseStore) Deliveries(ctx context.Context, id string) ([]Delivery, error) {
	rows, err := s.conn.Query(ctx,
		"SELECT payload_hash, status, event_count FROM "+deliveriesTable+
			" WHERE delivery_id = ? ORDER BY _block_number ASC", id)
	if err != nil {
		return nil, wrapErr("query deliveries", err)
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d := Delivery{ID: id}
		var status string
		if err := rows.Scan(&d.PayloadHash, &status, &d.EventCount); err != nil {
			return nil, wrapErr("scan deliveries", err)
		}
		d.Status = DeliveryStatus(status)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapErr("read deliveries", err)
	}
	return out, nil
}

// RecordDelivery implements Store.
func (s *ClickHouseStore) RecordDelivery(ctx context.Context, d Delivery) error {
	err := s.conn.Exec(ctx,
		"INSERT INTO "+deliveriesTable+" (delivery_id, payload_hash, status, event_count) VALUES (?, ?, ?, ?)",
		d.ID, d.PayloadHash, string(d.Status), d.EventCount)
	if err != nil {
		return wrapErr("record delivery", err)
	}
	return nil
}

// InsertEvents implements Store. The events go out as a single insert block.
func (s *ClickHouseStore) InsertEvents(ctx context.Context, events []Event) error {
	batch, err := s.conn.PrepareBatch(ctx, "INSERT INTO "+eventsTable+
		" (event_time, loki_time, node_id, backend_email, account, domain, root_domain, delivery_id, event_seq)")
	if err != nil {
		return wrapErr("prepare events", err)
	}
	for _, e := range events {
		if err := batch.Append(e.EventTime, e.LokiTime, e.NodeID, e.BackendEmail, e.Account,
			e.Domain, e.RootDomain, e.DeliveryID, e.EventSeq); err != nil {
			_ = batch.Abort()
			return wrapErr("append event", err)
		}
	}
	if err := batch.Send(); err != nil {
		return wrapErr("send events", err)
	}
	return nil
}

// queryCtx applies the ClickHouse-side execution limit.
func (s *ClickHouseStore) queryCtx(ctx context.Context) context.Context {
	secs := int(s.queryTimeout / time.Second)
	if s.queryTimeout%time.Second != 0 {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	return clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"max_execution_time": secs,
	}))
}

// where builds the shared WHERE clause. Every value is bound as a parameter.
func where(f Filter) (string, []any) {
	clauses := []string{
		"event_time >= fromUnixTimestamp64Micro(?)",
		"event_time < fromUnixTimestamp64Micro(?)",
	}
	args := []any{ceilMicro(f.From), ceilMicro(f.To)}
	if len(f.NodeIDs) > 0 {
		clauses = append(clauses, "node_id IN ?")
		args = append(args, f.NodeIDs)
	}
	if len(f.Accounts) > 0 {
		clauses = append(clauses, "account IN ?")
		args = append(args, f.Accounts)
	}
	if f.BackendEmail != "" {
		clauses = append(clauses, "backend_email = ?")
		args = append(args, f.BackendEmail)
	}
	if f.Domain != "" {
		clauses = append(clauses, "domain = ?")
		args = append(args, f.Domain)
	}
	if f.RootDomain != "" {
		clauses = append(clauses, "root_domain = ?")
		args = append(args, f.RootDomain)
	}
	return strings.Join(clauses, " AND "), args
}

// ceilMicro converts t to Unix microseconds, rounding up: stored times have
// microsecond precision, so "event_time >= t" equals ">= ceil(t)".
func ceilMicro(t time.Time) int64 {
	us := t.UnixMicro()
	if t.Nanosecond()%1000 != 0 {
		us++
	}
	return us
}

// Summary implements Store.
func (s *ClickHouseStore) Summary(ctx context.Context, f Filter) (Summary, error) {
	w, args := where(f)
	q := "SELECT " + uniqEvents + ", uniqExact(domain), uniqExact(root_domain), uniqExact(account), uniqExact(node_id)" +
		" FROM " + eventsTable + " WHERE " + w
	var out Summary
	row := s.conn.QueryRow(s.queryCtx(ctx), q, args...)
	if err := row.Scan(&out.RequestCount, &out.UniqueDomains, &out.UniqueRootDomains, &out.UniqueAccounts, &out.ActiveNodes); err != nil {
		return Summary{}, wrapErr("summary", err)
	}
	return out, nil
}

// MinuteCounts implements Store.
func (s *ClickHouseStore) MinuteCounts(ctx context.Context, f Filter) ([]TimeBucket, error) {
	w, args := where(f)
	q := "SELECT toInt64(toUnixTimestamp(toStartOfMinute(event_time))) AS m, " + uniqEvents +
		" FROM " + eventsTable + " WHERE " + w + " GROUP BY m ORDER BY m"
	rows, err := s.conn.Query(s.queryCtx(ctx), q, args...)
	if err != nil {
		return nil, wrapErr("minute counts", err)
	}
	defer rows.Close()
	var out []TimeBucket
	for rows.Next() {
		var sec int64
		var n uint64
		if err := rows.Scan(&sec, &n); err != nil {
			return nil, wrapErr("scan minute counts", err)
		}
		out = append(out, TimeBucket{Start: time.Unix(sec, 0).UTC(), Count: n})
	}
	if err := rows.Err(); err != nil {
		return nil, wrapErr("read minute counts", err)
	}
	return out, nil
}

// TopDomains implements Store.
func (s *ClickHouseStore) TopDomains(ctx context.Context, f Filter, group DomainGroup, limit int) ([]Ranked, error) {
	col := "root_domain"
	if group == GroupHost {
		col = "domain"
	}
	return s.top(ctx, f, col, limit)
}

// TopAccounts implements Store.
func (s *ClickHouseStore) TopAccounts(ctx context.Context, f Filter, limit int) ([]Ranked, error) {
	return s.top(ctx, f, "account", limit)
}

// TopNodes implements Store.
func (s *ClickHouseStore) TopNodes(ctx context.Context, f Filter, limit int) ([]Ranked, error) {
	return s.top(ctx, f, "node_id", limit)
}

// top ranks by event count (desc), then by the group key (ascending bytes).
// col is always one of a fixed set of column names, never user input.
func (s *ClickHouseStore) top(ctx context.Context, f Filter, col string, limit int) ([]Ranked, error) {
	w, args := where(f)
	q := "SELECT toString(" + col + ") AS k, " + uniqEvents + " AS c FROM " + eventsTable +
		" WHERE " + w + " GROUP BY k ORDER BY c DESC, k ASC LIMIT ?"
	rows, err := s.conn.Query(s.queryCtx(ctx), q, append(args, uint64(limit))...) //nolint:gosec // limit is validated to 1..100
	if err != nil {
		return nil, wrapErr("top "+col, err)
	}
	defer rows.Close()
	var out []Ranked
	for rows.Next() {
		var r Ranked
		if err := rows.Scan(&r.Key, &r.Count); err != nil {
			return nil, wrapErr("scan top "+col, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapErr("read top "+col, err)
	}
	return out, nil
}

// Ping implements Store.
func (s *ClickHouseStore) Ping(ctx context.Context) error {
	if err := s.conn.Ping(ctx); err != nil {
		return wrapErr("ping", err)
	}
	return nil
}

// Close implements Store.
func (s *ClickHouseStore) Close() error { return s.conn.Close() }
