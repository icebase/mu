package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/icebase/mu"
	"github.com/icebase/mu/internal/mu/app/metrics"
	"github.com/icebase/mu/pkg/v2fly"
	pb "github.com/icebase/mu/proto/v1"
	"github.com/twitchtv/twirp"
)

const (
	accessPollInterval = 15 * time.Second
	accessBatchEvents  = 1000
	accessReadBudget   = 64 << 20 // bytes read per pass; the loop continues immediately while a backlog remains
	accessPrefixLen    = 256
	accessLineReadBuf  = 64 << 10
	accessLineKeep     = 8 << 10
	accessRotatedQuiet = 5 * time.Second
	accessMaxSiblings  = 1024
	// accessMaxFuture is how far past the node clock a log timestamp may be. A larger gap means the
	// timestamp zone is misconfigured; reading on would send batches the server rejects.
	accessMaxFuture = 5 * time.Minute
)

var errAccessFuture = errors.New("access log timestamps are ahead of the node clock; check MU_V2FLY_ACCESS_LOG_TIMEZONE")

type accessReporter interface {
	ReportV2FlyAccess(context.Context, *pb.ReportV2FlyAccessRequest) (*pb.ReportV2FlyAccessResponse, error)
}

// accessCollector turns a V2Fly access log into batches of domain access events and reports them
// with at-least-once delivery. The server deduplicates by (node_id, batch_id).
type accessCollector struct {
	path     string
	loc      *time.Location
	store    *accessStore
	client   accessReporter
	newID    func() string
	quiet    time.Duration
	maxBatch int
	budget   int64
	now      func() time.Time
}

func newAccessCollector(path string, loc *time.Location, store *accessStore, client accessReporter) *accessCollector {
	return &accessCollector{
		path: path, loc: loc, store: store, client: client,
		newID: uuid.NewString, quiet: accessRotatedQuiet, maxBatch: accessBatchEvents, budget: accessReadBudget, now: time.Now,
	}
}

func (a *App) reportV2FlyAccess(ctx context.Context) {
	ticker := time.NewTicker(accessPollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := a.accessCollector.runOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("V2Fly access report failed", "error", err)
			metrics.ErrorsTotal.WithLabelValues("v2fly_access", "report_error").Inc()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// runOnce resends unsent batches first, then reads the log until it is caught up.
func (c *accessCollector) runOnce(ctx context.Context) error {
	for {
		if err := c.flush(ctx); err != nil {
			return err
		}
		more, err := c.collect()
		if err != nil {
			return err
		}
		if !more {
			return c.flush(ctx)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func (c *accessCollector) publishOutbox() {
	batches, events := c.store.pendingEvents()
	metrics.SetAccessOutbox(batches, events)
}

// flush sends pending batches in order. A failed batch stays at the head and is resent unchanged.
func (c *accessCollector) flush(ctx context.Context) error {
	defer c.publishOutbox()
	for {
		batch, ok := c.store.firstPending()
		if !ok {
			return nil
		}
		request := &pb.ReportV2FlyAccessRequest{BatchId: batch.ID, Events: make([]*pb.V2FlyAccessEvent, len(batch.Events))}
		for i, event := range batch.Events {
			request.Events[i] = &pb.V2FlyAccessEvent{
				AcceptedAtUnixMillis: event.AcceptedAtUnixMillis,
				BackendEmail:         event.BackendEmail,
				DestinationDomain:    event.Domain,
			}
		}
		if _, err := c.client.ReportV2FlyAccess(ctx, request); err != nil {
			if mu.ErrorCode(err) != twirp.InvalidArgument {
				return err
			}
			// A permanent refusal would otherwise block every later batch.
			slog.Error("MU Server rejected a V2Fly access batch as invalid; dropping it",
				"batch_id", batch.ID, "events", len(batch.Events), "error", err)
			metrics.AccessBatchesRejected.Inc()
			if err := c.store.finishFirst(batch.ID, true); err != nil {
				return err
			}
			continue
		}
		if err := c.store.finishFirst(batch.ID, false); err != nil {
			return err
		}
		metrics.AccessEventsReported.Add(float64(len(batch.Events)))
	}
}

type accessSource struct {
	file          *os.File
	info          os.FileInfo
	device, inode uint64
	hasIdentity   bool
}

func openAccessSource(path string) (*accessSource, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	source := &accessSource{file: file, info: info}
	source.device, source.inode, source.hasIdentity = fileIdentity(info)
	return source, nil
}

func (s *accessSource) close() { _ = s.file.Close() }

func (s *accessSource) prefix(offset int64) (int, string, error) {
	n := int(min(offset, accessPrefixLen))
	buf := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(s.file, 0, int64(n)), buf); err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(buf)
	return n, hex.EncodeToString(sum[:]), nil
}

// continues reports whether the source is the file the cursor was taken from and still holds
// everything before the cursor.
func (s *accessSource) continues(cursor *accessCursor) bool {
	if s.hasIdentity && (cursor.Device != s.device || cursor.Inode != s.inode) {
		return false
	}
	if cursor.Offset > s.info.Size() {
		return false
	}
	length, hash, err := s.prefix(int64(cursor.PrefixLen))
	return err == nil && length == cursor.PrefixLen && hash == cursor.PrefixHash
}

func (s *accessSource) cursorAt(offset int64) (*accessCursor, error) {
	length, hash, err := s.prefix(offset)
	if err != nil {
		return nil, err
	}
	return &accessCursor{Device: s.device, Inode: s.inode, Offset: offset, PrefixLen: length, PrefixHash: hash}, nil
}

// findRotated looks beside the log for the renamed file the cursor was reading.
func (c *accessCollector) findRotated(cursor *accessCursor) *accessSource {
	if cursor.Inode == 0 {
		return nil
	}
	directory, base := filepath.Split(c.path)
	if directory == "" {
		directory = "."
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	scanned := 0
	for _, entry := range entries {
		name := entry.Name()
		if name == base || !strings.HasPrefix(name, base) {
			continue
		}
		if scanned++; scanned > accessMaxSiblings {
			return nil
		}
		source, err := openAccessSource(filepath.Join(directory, name))
		if err != nil {
			continue
		}
		if source.hasIdentity && source.device == cursor.Device && source.inode == cursor.Inode && source.continues(cursor) {
			return source
		}
		source.close()
	}
	return nil
}

// collect reads new complete lines, committing each batch together with the cursor that follows
// its last line. It reports whether more data is waiting because the read budget ran out.
func (c *accessCollector) collect() (more bool, err error) {
	defer c.publishOutbox()
	if _, events := c.store.pendingEvents(); events >= maxAccessPendingEvents {
		return false, errors.New("access outbox is full; the log cursor has not advanced")
	}
	current, err := openAccessSource(c.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if current != nil {
		defer current.close()
	}
	cursor := c.store.snapshot().Cursor
	budget := c.budget
	if cursor != nil && (current == nil || !current.continues(cursor)) {
		more, resume, err := c.finishRotated(cursor, current, &budget)
		if err != nil || more || !resume {
			return more, err
		}
		cursor = c.store.snapshot().Cursor
	}
	if current == nil {
		return false, nil
	}
	var offset int64
	if cursor != nil {
		offset = cursor.Offset
	}
	done, err := c.consume(current, offset, false, nil, &budget)
	return !done, err
}

// finishRotated reads what remains of a file that was rotated away and moves the cursor to the
// start of the current file. more reports unfinished work, resume that the main read may proceed.
func (c *accessCollector) finishRotated(cursor *accessCursor, current *accessSource, budget *int64) (more, resume bool, err error) {
	old := c.findRotated(cursor)
	if old == nil {
		// Same file truncated or replaced, or the rotated file is gone: start the new file from its beginning.
		slog.Warn("V2Fly access log was rotated, truncated or replaced; reading from the start of the current file")
		metrics.AccessLogResets.Inc()
		return false, true, c.store.update(func(data *accessStateData) error {
			data.Cursor = nil
			return nil
		})
	}
	defer old.close()
	// The proxy may keep writing to the renamed file until it reopens the log.
	if time.Since(old.info.ModTime()) < c.quiet {
		return false, false, nil
	}
	var next *accessCursor
	if current != nil {
		if next, err = current.cursorAt(0); err != nil {
			return false, false, err
		}
	}
	done, err := c.consume(old, cursor.Offset, true, next, budget)
	if err != nil {
		return false, false, err
	}
	return !done, done, nil
}

// consume reads src from offset. When final is set the file will not grow, so a last line without
// a newline counts and the cursor moves to after once the end is reached.
func (c *accessCollector) consume(src *accessSource, offset int64, final bool, after *accessCursor, budget *int64) (bool, error) {
	info, err := src.file.Stat()
	if err != nil {
		return false, err
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(src.file, offset, max(0, info.Size()-offset)), accessLineReadBuf)
	var events []accessEvent
	position, committed := offset, offset
	commit := func(end bool) error {
		if len(events) == 0 && position == committed && !end {
			return nil
		}
		next := after
		if !end || !final {
			var err error
			if next, err = src.cursorAt(position); err != nil {
				return err
			}
		}
		err := c.store.update(func(data *accessStateData) error {
			if len(events) > 0 {
				pending := len(events)
				for _, batch := range data.Pending {
					pending += len(batch.Events)
				}
				if pending > maxAccessPendingEvents {
					return errors.New("access outbox is full; the log cursor has not advanced")
				}
				data.Pending = append(data.Pending, accessBatch{ID: c.newID(), Events: events})
			}
			data.Cursor = next
			return nil
		})
		if err != nil {
			return err
		}
		metrics.AccessEventsCollected.Add(float64(len(events)))
		events, committed = nil, position
		return nil
	}
	for {
		if *budget <= 0 {
			return false, commit(false)
		}
		line, consumed, complete, readErr := readAccessLine(reader)
		if consumed == 0 || (!complete && !final) {
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return false, errors.Join(readErr, commit(false))
			}
			break
		}
		event, skip := v2fly.ParseAccessLine(string(line), c.loc)
		if skip == v2fly.AccessOK && event.AcceptedAt.After(c.now().Add(accessMaxFuture)) {
			// Stop before this line so nothing is skipped or dropped; the cursor stays put until fixed.
			return false, errors.Join(errAccessFuture, commit(false))
		}
		position += int64(consumed)
		*budget -= int64(consumed)
		if skip != v2fly.AccessOK {
			metrics.AccessLinesSkipped.WithLabelValues(string(skip)).Inc()
			continue
		}
		events = append(events, accessEvent{
			AcceptedAtUnixMillis: event.AcceptedAt.UnixMilli(), BackendEmail: event.Email, Domain: event.Domain,
		})
		if len(events) >= c.maxBatch {
			if err := commit(false); err != nil {
				return false, err
			}
		}
	}
	return true, commit(true)
}

// readAccessLine returns one line without its terminator. consumed counts every byte read from the
// line, including a terminator; complete is false for an unterminated tail. Lines longer than
// accessLineKeep are drained but returned truncated, which the parser rejects.
func readAccessLine(reader *bufio.Reader) (line []byte, consumed int, complete bool, err error) {
	for {
		chunk, readErr := reader.ReadSlice('\n')
		consumed += len(chunk)
		if room := accessLineKeep + 1 - len(line); room > 0 {
			line = append(line, chunk[:min(len(chunk), room)]...)
		}
		switch {
		case readErr == nil:
			return bytes.TrimSuffix(line, []byte{'\n'}), consumed, true, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
			continue
		default:
			return line, consumed, false, readErr
		}
	}
}

func accessLocation(name string) (*time.Location, error) {
	if name == "" || strings.EqualFold(name, "local") {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("MU_V2FLY_ACCESS_LOG_TIMEZONE: %w", err)
	}
	return loc, nil
}
