package app

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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
	// accessMinDateDigits separates date suffixes (20261202) from rotation indexes (1, 2, ... 9999).
	accessMinDateDigits = 6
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
	quiet    time.Duration
	maxBatch int
	budget   int64
	now      func() time.Time
}

func newAccessCollector(path string, loc *time.Location, store *accessStore, client accessReporter) *accessCollector {
	return &accessCollector{
		path: path, loc: loc, store: store, client: client,
		quiet: accessRotatedQuiet, maxBatch: accessBatchEvents, budget: accessReadBudget, now: time.Now,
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
			if err := c.refused(batch, err); err != nil {
				return err
			}
			continue
		}
		if err := c.store.acknowledgeFirst(batch.ID); err != nil {
			return err
		}
		metrics.AccessEventsReported.Add(float64(len(batch.Events)))
	}
}

// refused handles `invalid_argument`. The server stores a batch whole or not at all, so a refusal
// stored nothing: the batch is split and each half sent again, which isolates the invalid events
// while every valid one is still delivered. An event refused on its own is kept in the state file
// (see accessStateData.Quarantined) instead of blocking the queue or being silently deleted.
func (c *accessCollector) refused(batch accessBatch, cause error) error {
	metrics.AccessBatchesRejected.Inc()
	if len(batch.Events) > 1 {
		slog.Warn("MU Server refused a V2Fly access batch as invalid; splitting it to isolate the invalid events",
			"batch_id", batch.ID, "events", len(batch.Events), "error", cause)
		return c.store.splitFirst(batch.ID)
	}
	event := batch.Events[0]
	slog.Error("MU Server refused a single V2Fly access event as invalid; quarantined in the access state file",
		"batch_id", batch.ID, "accepted_at_unix_millis", event.AcceptedAtUnixMillis, "domain", event.Domain, "error", cause)
	metrics.AccessEventsQuarantined.Inc()
	return c.store.quarantineFirst(batch.ID)
}

type accessSource struct {
	name          string // base name in the log directory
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
	source := &accessSource{name: filepath.Base(path), file: file, info: info}
	source.device, source.inode, source.hasIdentity = fileIdentity(info)
	return source, nil
}

func (s *accessSource) close() { _ = s.file.Close() }

func (s *accessSource) fileID() accessFileID {
	return accessFileID{Device: s.device, Inode: s.inode, Size: s.info.Size(), ModTimeNanos: s.info.ModTime().UnixNano()}
}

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
	cursor := c.store.cursor()
	budget := c.budget
	// Walk every rotated generation, oldest first, until the cursor is on the current file.
	for cursor != nil && (current == nil || !current.continues(cursor)) {
		more, moved, err := c.finishRotated(cursor, current, &budget)
		if err != nil || more || !moved {
			return more, err
		}
		cursor = c.store.cursor()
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

// finishRotated reads what remains of the file the cursor points at, which is no longer at the
// log path, then moves the cursor to the next generation: the oldest unread rotated file or, when
// there is none, the current file. more reports unfinished work; moved reports that the cursor
// now points at a different file (or was reset), so the caller should look again.
func (c *accessCollector) finishRotated(cursor *accessCursor, current *accessSource, budget *int64) (more, moved bool, err error) {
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
	next, err := c.successor(old, current)
	if err != nil {
		return false, false, err
	}
	if next == nil {
		// Nothing to move on to yet, for example while the log is being rotated and the new file is
		// missing. Keep the cursor on the old file at the end of what was read: if the rotation is
		// undone, reading resumes there instead of starting over and counting events twice.
		done, err := c.consume(old, cursor.Offset, false, nil, budget)
		return !done, false, err
	}
	done, err := c.consume(old, cursor.Offset, true, next, budget)
	if err != nil {
		return false, false, err
	}
	return !done, done, nil
}

// successor returns the cursor for the file that follows old: the oldest unread rotated sibling,
// otherwise the current file, otherwise nil.
func (c *accessCollector) successor(old, current *accessSource) (*accessCursor, error) {
	if sibling := c.nextRotated(old); sibling != nil {
		defer sibling.close()
		return sibling.cursorAt(0)
	}
	if current != nil {
		return current.cursorAt(0)
	}
	return nil, nil
}

// rotatedName matches names such as access.log.1, access.log-20261202 or access.log.2026-12-02,
// and not copies, backups or compressed files.
func rotatedName(base, name string) bool {
	suffix, found := strings.CutPrefix(name, base)
	if !found || len(suffix) < 2 || (suffix[0] != '.' && suffix[0] != '-') {
		return false
	}
	return strings.Trim(suffix[1:], "0123456789.-_") == "" && suffix[1] != '.' && suffix[1] != '-'
}

// generationOrder tells which of two files holds older log lines: negative when a is older, positive
// when b is older, zero when it cannot tell. Names decide whenever they follow one rotation scheme,
// because a proxy may keep writing to a renamed file and so skew its modification time:
//
//   - small numbers (access.log.1, access.log.2): the higher number is older, as in logrotate;
//   - dates (access.log-20261202, access.log.2026-12-02): the smaller date is older.
//
// Any other combination falls back to modification times.
func generationOrder(base string, a, b *accessSource) int {
	sa, sb := strings.TrimPrefix(a.name, base), strings.TrimPrefix(b.name, base)
	if na, ok := rotationIndex(sa); ok {
		if nb, ok := rotationIndex(sb); ok && na != nb {
			return cmp.Compare(nb, na)
		}
	}
	if isRotationDate(sa) && isRotationDate(sb) && len(sa) == len(sb) && sa != sb {
		return strings.Compare(sa, sb)
	}
	return a.info.ModTime().Compare(b.info.ModTime())
}

// rotationIndex parses ".N" with a short number; longer digit runs are dates, not indexes.
func rotationIndex(suffix string) (int, bool) {
	digits, found := strings.CutPrefix(suffix, ".")
	if !found || digits == "" || len(digits) > 4 || strings.Trim(digits, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}

// isRotationDate reports whether the suffix looks like -20261202, .20261202 or .2026-12-02.
func isRotationDate(suffix string) bool {
	if len(suffix) < 7 || (suffix[0] != '.' && suffix[0] != '-') {
		return false
	}
	digits := 0
	for _, char := range suffix[1:] {
		switch {
		case char >= '0' && char <= '9':
			digits++
		case char != '-' && char != '.' && char != '_':
			return false
		}
	}
	return digits >= accessMinDateDigits
}

// nextRotated finds the oldest rotated file that is newer than old and was not read yet.
func (c *accessCollector) nextRotated(old *accessSource) *accessSource {
	directory, base := filepath.Split(c.path)
	if directory == "" {
		directory = "."
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	var best *accessSource
	scanned := 0
	for _, entry := range entries {
		if !rotatedName(base, entry.Name()) {
			continue
		}
		if scanned++; scanned > accessMaxSiblings {
			break
		}
		source, err := openAccessSource(filepath.Join(directory, entry.Name()))
		if err != nil {
			continue
		}
		sameAsOld := source.hasIdentity && source.device == old.device && source.inode == old.inode
		if sameAsOld || !source.info.Mode().IsRegular() || generationOrder(base, old, source) > 0 || c.store.isDone(source.fileID()) {
			source.close()
			continue
		}
		if best == nil || generationOrder(base, source, best) < 0 {
			if best != nil {
				best.close()
			}
			best = source
			continue
		}
		source.close()
	}
	return best
}

// consume reads src from offset. When final is set the file will not grow, so a last line without
// a newline counts and the cursor moves to after once the end is reached; src is then recorded as done.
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
		var done *accessFileID
		if end && final {
			id := src.fileID()
			done = &id
		}
		if err := c.store.commitRead(next, events, done); err != nil {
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
