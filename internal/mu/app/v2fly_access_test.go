package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/icebase/mu"
	pb "github.com/icebase/mu/proto/v1"
	"github.com/twitchtv/twirp"
	"google.golang.org/protobuf/encoding/protojson"
)

// scriptedAccessServer stands in for the MU Server. Each call consumes one scripted outcome;
// "lose" records the batch as committed and then fails the response.
type scriptedAccessServer struct {
	mu       sync.Mutex
	script   []string
	received []*pb.ReportV2FlyAccessRequest
	accepted map[string]int // events counted once per batch ID, as a deduplicating server would
	// refuse makes the server reject, as invalid and without storing anything, any batch with this domain.
	refuse string
}

func (s *scriptedAccessServer) ReportV2FlyAccess(_ context.Context, req *pb.ReportV2FlyAccessRequest) (*pb.ReportV2FlyAccessResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received = append(s.received, req)
	for _, event := range req.GetEvents() {
		if s.refuse != "" && event.GetDestinationDomain() == s.refuse {
			return nil, twirp.InvalidArgumentError("events", "refused")
		}
	}
	outcome := "ok"
	if len(s.script) > 0 {
		outcome, s.script = s.script[0], s.script[1:]
	}
	switch outcome {
	case "unavailable":
		return nil, twirp.NewError(twirp.Unavailable, "down")
	case "invalid":
		return nil, twirp.InvalidArgumentError("events", "bad")
	}
	if s.accepted == nil {
		s.accepted = make(map[string]int)
	}
	s.accepted[req.GetBatchId()] = len(req.GetEvents())
	if outcome == "lose" {
		return nil, twirp.NewError(twirp.Unavailable, "response lost")
	}
	return &pb.ReportV2FlyAccessResponse{}, nil
}

func (s *scriptedAccessServer) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, count := range s.accepted {
		total += count
	}
	return total
}

type accessFixture struct {
	t      *testing.T
	dir    string
	log    string
	server *scriptedAccessServer
	client *mu.Client
	store  *accessStore
	col    *accessCollector
}

func newAccessFixture(t *testing.T, script ...string) *accessFixture {
	t.Helper()
	dir := t.TempDir()
	server := &scriptedAccessServer{script: script}
	handler := pb.NewV2FlyAccessServiceServer(server, twirp.WithServerPathPrefix(""))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	f := &accessFixture{t: t, dir: dir, log: filepath.Join(dir, "access.log"), server: server,
		client: mu.NewClient(srv.URL, "token", "node-1")}
	f.open()
	return f
}

// open starts a collector over the saved state, as after a restart.
func (f *accessFixture) open() {
	f.t.Helper()
	if f.store != nil {
		_ = f.store.Close()
	}
	store, err := openAccessStore(filepath.Join(f.dir, "state.json.v2fly-access"), "node-1", f.log)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = store.Close() })
	f.store = store
	f.col = newAccessCollector(f.log, time.UTC, store, f.client)
	f.col.quiet = 0
}

func (f *accessFixture) write(lines ...string) {
	f.t.Helper()
	file, err := os.OpenFile(f.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	for _, line := range lines {
		if _, err := file.WriteString(line); err != nil {
			f.t.Fatal(err)
		}
	}
}

func accessLine(second int, email, destination string) string {
	return fmt.Sprintf("2026/12/01 21:56:%02d from tcp:203.0.113.9:5000 accepted %s [proxy] email: %s\n", second, destination, email)
}

func (f *accessFixture) events() []string {
	var out []string
	for _, request := range f.server.received {
		for _, event := range request.Events {
			out = append(out, fmt.Sprintf("%d %s %s", event.AcceptedAtUnixMillis, event.BackendEmail, event.DestinationDomain))
		}
	}
	return out
}

func TestAccessCollectorReportsDomainEventsOnly(t *testing.T) {
	f := newAccessFixture(t)
	f.write(
		accessLine(1, "u1@loxcloud.com", "tcp:Example.com:443"),
		accessLine(2, "u1@loxcloud.com#vless", "tcp:93.184.216.34:443"),
		accessLine(3, "u2@loxcloud.com#vless", "udp:cdn.example.net:443"),
		"2026/12/02 21:56:04 from tcp:203.0.113.9:5000 rejected tcp:blocked.example:443\n",
		"not an access line\n",
	)
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 12, 1, 21, 56, 0, 0, time.UTC).UnixMilli()
	want := []string{
		fmt.Sprintf("%d u1@loxcloud.com example.com", stamp+1000),
		fmt.Sprintf("%d u2@loxcloud.com#vless cdn.example.net", stamp+3000),
	}
	if got := f.events(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for _, event := range f.server.received[0].Events {
		if event.UplinkBytes != nil || event.DownlinkBytes != nil {
			t.Fatal("access-log events must leave byte counts absent")
		}
	}
	if f.server.received[0].NodeId != "node-1" {
		t.Fatalf("node id = %q", f.server.received[0].NodeId)
	}
	if batches, events := f.store.pendingEvents(); batches != 0 || events != 0 {
		t.Fatalf("acknowledged batch left in the outbox: %d/%d", batches, events)
	}
	// A second pass finds nothing new.
	if err := f.col.runOnce(t.Context()); err != nil || len(f.server.received) != 1 {
		t.Fatalf("second pass: err=%v batches=%d", err, len(f.server.received))
	}
}

func TestAccessCollectorResendsLostResponseWithSameBatch(t *testing.T) {
	f := newAccessFixture(t, "lose")
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"), accessLine(2, "u1@loxcloud.com", "tcp:a.example:443"))
	if err := f.col.runOnce(t.Context()); err == nil {
		t.Fatal("expected the lost response to fail the pass")
	}
	// More log arrives and the collector restarts before retrying.
	f.write(accessLine(3, "u2@loxcloud.com", "tcp:b.example:443"))
	f.open()
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.server.received) != 3 {
		t.Fatalf("calls = %d, want the lost batch, its retry and the new batch", len(f.server.received))
	}
	first, retry, next := f.server.received[0], f.server.received[1], f.server.received[2]
	if first.BatchId != retry.BatchId || len(retry.Events) != 2 {
		t.Fatalf("retry used batch %q with %d events, want %q with 2", retry.BatchId, len(retry.Events), first.BatchId)
	}
	if next.BatchId == first.BatchId || len(next.Events) != 1 {
		t.Fatalf("new events were merged into an old batch: %v", next)
	}
	if total := f.server.total(); total != 3 {
		t.Fatalf("server counted %d events, want 3", total)
	}
}

func TestAccessCollectorRestartDoesNotRegroupEvents(t *testing.T) {
	f := newAccessFixture(t, "unavailable", "unavailable")
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"))
	if _, err := f.col.collect(); err != nil {
		t.Fatal(err)
	}
	f.open()
	// Re-reading after restart must not queue the same line twice.
	if _, err := f.col.collect(); err != nil {
		t.Fatal(err)
	}
	if batches, events := f.store.pendingEvents(); batches != 1 || events != 1 {
		t.Fatalf("outbox = %d batches, %d events; want 1 and 1", batches, events)
	}
	if err := f.col.runOnce(t.Context()); err == nil {
		t.Fatal("expected unavailable server")
	}
	f.open()
	if err := f.col.runOnce(t.Context()); err == nil {
		t.Fatal("expected unavailable server")
	}
	f.open()
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.server.total() != 1 || len(f.server.received) != 3 {
		t.Fatalf("total=%d calls=%d", f.server.total(), len(f.server.received))
	}
	for _, request := range f.server.received {
		if request.BatchId != f.server.received[0].BatchId {
			t.Fatal("retries changed the batch id")
		}
	}
}

func TestAccessCollectorWaitsForCompleteLines(t *testing.T) {
	f := newAccessFixture(t)
	line := accessLine(1, "u1@loxcloud.com", "tcp:a.example:443")
	f.write(line[:30])
	if err := f.col.runOnce(t.Context()); err != nil || len(f.server.received) != 0 {
		t.Fatalf("partial line was consumed: err=%v calls=%d", err, len(f.server.received))
	}
	f.write(line[30:])
	if err := f.col.runOnce(t.Context()); err != nil || f.server.total() != 1 {
		t.Fatalf("completed line was not reported: err=%v total=%d", err, f.server.total())
	}
}

func TestAccessCollectorSplitsLargeBacklogIntoStableBatches(t *testing.T) {
	f := newAccessFixture(t)
	f.col.maxBatch = 3
	for i := 0; i < 7; i++ {
		f.write(accessLine(i, "u1@loxcloud.com", "tcp:a.example:443"))
	}
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, request := range f.server.received {
		sizes = append(sizes, len(request.Events))
	}
	if fmt.Sprint(sizes) != "[3 3 1]" || f.server.total() != 7 {
		t.Fatalf("batch sizes = %v total = %d", sizes, f.server.total())
	}
}

func TestAccessCollectorReadBudgetContinuesWithoutLoss(t *testing.T) {
	f := newAccessFixture(t)
	f.col.budget = int64(len(accessLine(0, "u1@loxcloud.com", "tcp:a.example:443")) * 2)
	for i := 0; i < 5; i++ {
		f.write(accessLine(i, "u1@loxcloud.com", "tcp:a.example:443"))
	}
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.server.total() != 5 || len(f.events()) != 5 {
		t.Fatalf("reported %d events", f.server.total())
	}
}

func TestAccessCollectorRotationByRename(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:old-a.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Events land in the old file, which is then renamed and replaced.
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:old-b.example:443"))
	if err := os.Rename(f.log, f.log+".1"); err != nil {
		t.Fatal(err)
	}
	f.write(accessLine(3, "u2@loxcloud.com", "tcp:new-a.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The old file gets compressed away; later events keep flowing from the new file.
	if err := os.Remove(f.log + ".1"); err != nil {
		t.Fatal(err)
	}
	f.write(accessLine(4, "u2@loxcloud.com", "tcp:new-b.example:443"))
	f.open()
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	var domains []string
	for _, event := range f.events() {
		domains = append(domains, strings.Fields(event)[2])
	}
	want := "old-a.example old-b.example new-a.example new-b.example"
	if strings.Join(domains, " ") != want {
		t.Fatalf("domains = %v, want %s", domains, want)
	}
}

func TestAccessCollectorRotatedFileIsReadOnlyOnceQuiet(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	if err := os.Rename(f.log, f.log+".1"); err != nil {
		t.Fatal(err)
	}
	f.write(accessLine(3, "u1@loxcloud.com", "tcp:c.example:443"))
	f.col.quiet = time.Hour // the proxy may still be writing to the renamed file
	if err := f.col.runOnce(t.Context()); err != nil || f.server.total() != 1 {
		t.Fatalf("read before the rotated file went quiet: err=%v total=%d", err, f.server.total())
	}
	f.col.quiet = 0
	if err := f.col.runOnce(t.Context()); err != nil || f.server.total() != 3 {
		t.Fatalf("after quiet period: err=%v total=%d", err, f.server.total())
	}
}

func TestAccessCollectorTruncatedLogRestartsWithoutRepeating(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"), accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// copytruncate: same inode, shorter file with different content.
	if err := os.WriteFile(f.log, []byte(accessLine(30, "u2@loxcloud.com", "tcp:c.example:443")), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Refilled beyond the old offset before the next poll: the prefix no longer matches.
	var refill string
	for i := 31; i < 36; i++ {
		refill += accessLine(i, "u3@loxcloud.com", "tcp:d.example:443")
	}
	if err := os.WriteFile(f.log, []byte(refill), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.server.total(); got != 2+1+5 {
		t.Fatalf("total = %d, want 8", got)
	}
}

func TestAccessCollectorDropsPermanentlyRejectedBatch(t *testing.T) {
	f := newAccessFixture(t, "invalid")
	f.col.maxBatch = 1
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"), accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.server.total() != 1 || f.store.snapshot().Rejected != 1 {
		t.Fatalf("total=%d rejected=%d; the second batch must not be blocked by the first", f.server.total(), f.store.snapshot().Rejected)
	}
}

func TestAccessStoreBindsNodeAndNewLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.access")
	store, err := openAccessStore(path, "node-1", "/var/log/a")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.update(func(data *accessStateData) error {
		data.Cursor = &accessCursor{Offset: 10}
		data.Pending = []accessBatch{{ID: "b", Events: []accessEvent{{AcceptedAtUnixMillis: 1, BackendEmail: "e", Domain: "d.example"}}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	if _, err := openAccessStore(path, "other-node", "/var/log/a"); err == nil {
		t.Fatal("state of another node was accepted")
	}
	store, err = openAccessStore(path, "node-1", "/var/log/other")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	data := store.snapshot()
	if data.Cursor != nil || len(data.Pending) != 1 {
		t.Fatalf("new log file must reset the cursor and keep unsent batches: %+v", data)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("state permissions: %v %v", info, err)
	}
	if _, err := openAccessStore(path, "node-1", "/var/log/other"); err == nil {
		t.Fatal("two processes opened the same access state")
	}
}

func TestErrorCodeSurvivesSanitizedClientError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = twirp.WriteError(w, twirp.InvalidArgumentError("events", "secret detail"))
	}))
	defer server.Close()
	_, err := mu.NewClient(server.URL, "token", "node-1").ReportV2FlyAccess(t.Context(), &pb.ReportV2FlyAccessRequest{BatchId: "b"})
	if mu.ErrorCode(err) != twirp.InvalidArgument || strings.Contains(err.Error(), "secret") {
		t.Fatalf("code=%q err=%v", mu.ErrorCode(err), err)
	}
	if mu.ErrorCode(errors.New("x")) != "" {
		t.Fatal("non-API errors have no code")
	}
}

func TestAppReportsAccessLogEndToEnd(t *testing.T) {
	server := &scriptedAccessServer{script: []string{"lose"}}
	access := pb.NewV2FlyAccessServiceServer(server, twirp.WithServerPathPrefix(""))
	srv := httptest.NewServer(access)
	defer srv.Close()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "access.log")
	if err := os.WriteFile(logPath, []byte(accessLine(1, "u1@loxcloud.com#vless", "tcp:Example.com:443")+accessLine(2, "u1@loxcloud.com", "tcp:1.2.3.4:443")), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MU_METRICS_ENABLED", "false")
	cfg := ConfigFromEnv()
	cfg.MuNodeID, cfg.MuAPIBaseURL, cfg.MuAPIToken = "node-1", srv.URL, "token"
	cfg.StateFile = filepath.Join(dir, "state.json")
	cfg.V2FlyAccessLogFile, cfg.V2FlyAccessLogTimezone = logPath, "UTC"
	app := New(cfg)
	if err := app.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	if err := app.accessCollector.runOnce(t.Context()); err == nil {
		t.Fatal("first response is lost; expected an error")
	}
	if err := app.accessCollector.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(server.received) != 2 || server.received[0].BatchId != server.received[1].BatchId || server.total() != 1 {
		t.Fatalf("calls=%d total=%d", len(server.received), server.total())
	}
	if event := server.received[1].Events[0]; event.BackendEmail != "u1@loxcloud.com#vless" || event.DestinationDomain != "example.com" {
		t.Fatalf("unexpected event %v", event)
	}
}

func TestAccessCollectorRefusesTimestampsFromTheFuture(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"))
	// The log is written in UTC but read as UTC-8: every event looks eight hours ahead.
	f.col.now = func() time.Time { return time.Date(2026, 12, 1, 21, 56, 0, 0, time.UTC).Add(-8 * time.Hour) }
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	err := f.col.runOnce(t.Context())
	if err == nil || !strings.Contains(err.Error(), "MU_V2FLY_ACCESS_LOG_TIMEZONE") {
		t.Fatalf("err = %v", err)
	}
	if len(f.server.received) != 0 || f.store.snapshot().Cursor != nil {
		t.Fatal("misconfigured timestamps must neither be reported nor skipped")
	}
	f.col.now = func() time.Time { return time.Date(2026, 12, 1, 21, 57, 0, 0, time.UTC) }
	if err := f.col.runOnce(t.Context()); err != nil || f.server.total() != 2 {
		t.Fatalf("after fixing the clock: err=%v total=%d", err, f.server.total())
	}
}

func (f *accessFixture) rotate(from, to string) {
	f.t.Helper()
	if err := os.Rename(from, to); err != nil {
		f.t.Fatal(err)
	}
}

func (f *accessFixture) touch(path string, at time.Time) {
	f.t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		f.t.Fatal(err)
	}
}

func (f *accessFixture) domains() string {
	var domains []string
	for _, event := range f.events() {
		domains = append(domains, strings.Fields(event)[2])
	}
	return strings.Join(domains, " ")
}

func TestAccessCollectorReadsEveryGenerationAfterTwoRotations(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:gen1.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The collector is stopped while the log rotates twice: access.log -> .1 -> .2.
	base := time.Now().Add(-time.Hour)
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:gen1-tail.example:443"))
	f.touch(f.log, base)
	f.rotate(f.log, f.log+".1")
	f.write(accessLine(3, "u1@loxcloud.com", "tcp:gen2.example:443"))
	f.touch(f.log, base.Add(time.Minute))
	f.rotate(f.log+".1", f.log+".2")
	f.rotate(f.log, f.log+".1")
	f.write(accessLine(4, "u1@loxcloud.com", "tcp:gen3.example:443"))
	f.open()
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := f.domains(), "gen1.example gen1-tail.example gen2.example gen3.example"; got != want {
		t.Fatalf("domains = %q, want %q", got, want)
	}
	// Nothing is read twice on later passes.
	f.write(accessLine(5, "u1@loxcloud.com", "tcp:gen4.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil || f.server.total() != 5 {
		t.Fatalf("err=%v total=%d", err, f.server.total())
	}
}

func TestAccessCollectorGenerationsWithEqualModTimesAreReadOnce(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:gen1.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	f.touch(f.log, stamp)
	f.rotate(f.log, f.log+".1")
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:gen2.example:443"))
	f.touch(f.log, stamp)
	f.rotate(f.log+".1", f.log+".2")
	f.rotate(f.log, f.log+".1")
	f.write(accessLine(3, "u1@loxcloud.com", "tcp:gen3.example:443"))
	for range 3 { // coarse clocks: every generation reports the same modification time
		if err := f.col.runOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.domains(), "gen1.example gen2.example gen3.example"; got != want {
		t.Fatalf("domains = %q, want %q", got, want)
	}
}

func TestAccessCollectorRotationRollbackDoesNotRepeatEvents(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The log is renamed away and the new file does not exist yet.
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	f.rotate(f.log, f.log+".1")
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The rotation is undone, and the proxy keeps writing to the original file.
	f.rotate(f.log+".1", f.log)
	f.write(accessLine(3, "u1@loxcloud.com", "tcp:c.example:443"))
	f.open()
	for range 2 {
		if err := f.col.runOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.domains(), "a.example b.example c.example"; got != want || f.server.total() != 3 {
		t.Fatalf("domains = %q (server counted %d), want %q", got, f.server.total(), want)
	}
}

func TestAccessCollectorRotationWithDelayedNewFile(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	f.rotate(f.log, f.log+".1")
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.write(accessLine(3, "u2@loxcloud.com", "tcp:c.example:443")) // the proxy creates the new file
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := f.domains(), "a.example b.example c.example"; got != want {
		t.Fatalf("domains = %q, want %q", got, want)
	}
}

func TestAccessCollectorSplitsRefusedBatchAndQuarantinesOnlyInvalidEvents(t *testing.T) {
	f := newAccessFixture(t)
	f.server.refuse = "bad.example"
	f.write(
		accessLine(1, "u1@loxcloud.com", "tcp:ok-1.example:443"),
		accessLine(2, "u1@loxcloud.com", "tcp:ok-2.example:443"),
		accessLine(3, "u1@loxcloud.com", "tcp:bad.example:443"),
		accessLine(4, "u1@loxcloud.com", "tcp:ok-3.example:443"),
		accessLine(5, "u1@loxcloud.com", "tcp:ok-4.example:443"),
	)
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.server.total() != 4 {
		t.Fatalf("server stored %d events, want the 4 valid ones", f.server.total())
	}
	state := f.store.snapshot()
	if len(state.Quarantined) != 1 || state.Quarantined[0].Domain != "bad.example" || state.Rejected != 1 {
		t.Fatalf("quarantine = %+v rejected=%d", state.Quarantined, state.Rejected)
	}
	if batches, _ := f.store.pendingEvents(); batches != 0 {
		t.Fatal("the outbox must be empty after isolating the invalid event")
	}
	// The quarantined event survives a restart.
	f.open()
	if len(f.store.snapshot().Quarantined) != 1 {
		t.Fatal("quarantine was not persisted")
	}
}

// dropAfterCommit forwards each request to the receiver and then closes the connection instead of
// answering, for the first `drops` requests. Request bodies are recorded verbatim.
type dropAfterCommit struct {
	next   http.Handler
	mu     sync.Mutex
	drops  int
	bodies [][]byte
}

func (d *dropAfterCommit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	d.mu.Lock()
	d.bodies = append(d.bodies, body)
	drop := d.drops > 0
	if drop {
		d.drops--
	}
	d.mu.Unlock()
	if !drop {
		d.next.ServeHTTP(w, r)
		return
	}
	d.next.ServeHTTP(httptest.NewRecorder(), r) // the receiver commits, the node never hears about it
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func TestAccessCollectorRetriesIdenticalRequestAfterDroppedResponse(t *testing.T) {
	server := &scriptedAccessServer{}
	handler := &dropAfterCommit{next: pb.NewV2FlyAccessServiceServer(server, twirp.WithServerPathPrefix("")), drops: 1}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	f := newAccessFixture(t)
	f.client = mu.NewClient(srv.URL, "token", "node-1")
	f.open()
	f.write(
		accessLine(1, "u1@loxcloud.com", "tcp:Example.com:443"),
		accessLine(2, "u2@loxcloud.com#vless", "udp:cdn.example.net:443"),
	)
	if err := f.col.runOnce(t.Context()); err == nil {
		t.Fatal("the dropped response must fail the pass")
	}
	// New log lines arrive and the collector restarts before retrying.
	f.write(accessLine(3, "u3@loxcloud.com", "tcp:late.example:443"))
	f.open()
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(handler.bodies) != 3 {
		t.Fatalf("requests = %d, want original, identical retry and the new batch", len(handler.bodies))
	}
	if !bytes.Equal(handler.bodies[0], handler.bodies[1]) {
		t.Fatalf("retry differs from the committed request:\n%s\n%s", handler.bodies[0], handler.bodies[1])
	}
	var committed pb.ReportV2FlyAccessRequest
	if err := protojson.Unmarshal(handler.bodies[0], &committed); err != nil {
		t.Fatal(err)
	}
	want := []string{
		fmt.Sprintf("%d u1@loxcloud.com example.com", time.Date(2026, 12, 1, 21, 56, 1, 0, time.UTC).UnixMilli()),
		fmt.Sprintf("%d u2@loxcloud.com#vless cdn.example.net", time.Date(2026, 12, 1, 21, 56, 2, 0, time.UTC).UnixMilli()),
	}
	var got []string
	for _, event := range committed.Events {
		got = append(got, fmt.Sprintf("%d %s %s", event.AcceptedAtUnixMillis, event.BackendEmail, event.DestinationDomain))
	}
	if strings.Join(got, "|") != strings.Join(want, "|") || committed.NodeId != "node-1" {
		t.Fatalf("committed request = %v node=%q, want %v", got, committed.NodeId, want)
	}
	if server.total() != 3 {
		t.Fatalf("server counted %d events, want 3", server.total())
	}
}

// snapshot returns a deep copy of the persisted state for assertions.
func (s *accessStore) snapshot() accessStateData {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneAccessState(s.data)
}

func (f *accessFixture) appendTo(path string, lines ...string) {
	f.t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		f.t.Fatal(err)
	}
}

// The proxy keeps writing to a renamed file until it reopens its log, so an older generation can have
// a newer modification time than the generation after it.
func TestAccessCollectorOrdersNumberedGenerationsByNumberNotModTime(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.rotate(f.log, f.log+".2")
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	f.appendTo(f.log+".2", accessLine(3, "u1@loxcloud.com", "tcp:c.example:443")) // late write to the oldest file
	f.rotate(f.log, f.log+".1")
	f.write(accessLine(4, "u1@loxcloud.com", "tcp:d.example:443"))
	now := time.Now()
	f.touch(f.log+".1", now.Add(-2*time.Hour))
	f.touch(f.log+".2", now.Add(-time.Hour)) // newer than .1 although it is the older generation
	f.open()
	for range 3 {
		if err := f.col.runOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.domains(), "a.example c.example b.example d.example"; got != want {
		t.Fatalf("domains = %q, want %q", got, want)
	}
}

func TestAccessCollectorOrdersDatedGenerationsByDateNotModTime(t *testing.T) {
	f := newAccessFixture(t)
	f.write(accessLine(1, "u1@loxcloud.com", "tcp:a.example:443"))
	if err := f.col.runOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.rotate(f.log, f.log+"-20261201")
	f.write(accessLine(2, "u1@loxcloud.com", "tcp:b.example:443"))
	f.appendTo(f.log+"-20261201", accessLine(3, "u1@loxcloud.com", "tcp:c.example:443"))
	f.rotate(f.log, f.log+"-20261202")
	f.write(accessLine(4, "u1@loxcloud.com", "tcp:d.example:443"))
	now := time.Now()
	f.touch(f.log+"-20261202", now.Add(-2*time.Hour))
	f.touch(f.log+"-20261201", now.Add(-time.Hour))
	f.open()
	for range 3 {
		if err := f.col.runOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := f.domains(), "a.example c.example b.example d.example"; got != want {
		t.Fatalf("domains = %q, want %q", got, want)
	}
}
