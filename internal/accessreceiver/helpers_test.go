package accessreceiver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/icebase/mu/proto/access/v1/accessv1connect"
)

const (
	testIngestToken = "ingest-token-0123456789"
	testQueryToken  = "query-token-0123456789a"
)

func testConfig(t *testing.T, mutate func(*Config)) *Config {
	t.Helper()
	cfg := &Config{Access: Settings{
		IngestTokenEnv: "T_INGEST",
		QueryTokenEnv:  "T_QUERY",
		LogTimezone:    "Asia/Shanghai",
		Node:           NodeSettings{Map: map[string]string{"hk-1": "hk-1", "us-1": "us-1", "n": "n"}},
		ClickHouse:     ClickHouseSettings{Addr: []string{"unused:9000"}},
	}}
	if mutate != nil {
		mutate(cfg)
	}
	env := map[string]string{"T_INGEST": testIngestToken, "T_QUERY": testQueryToken}
	if err := cfg.resolve(func(k string) string { return env[k] }); err != nil {
		t.Fatalf("resolve config: %v", err)
	}
	return cfg
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fixtureBatch(t *testing.T) Batch {
	t.Helper()
	b, err := ParseLokiPush(readFixture(t, "loki_push.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// memStore is an in-memory Store with failure injection. Queries return canned
// values; ClickHouse-backed tests cover the real query semantics.
type memStore struct {
	mu         sync.Mutex
	deliveries []Delivery
	events     []Event
	seq        int

	// Failure injection: the nth (1-based) call of op fails. When after is
	// set the write is applied first and the response is lost.
	fail  map[string]failure
	calls map[string]int

	summary Summary
	err     error
}

type failure struct {
	nth   int
	after bool
	err   error
}

func newMemStore() *memStore {
	return &memStore{fail: map[string]failure{}, calls: map[string]int{}}
}

// injected reports the failure to apply for this call of op, if any.
func (m *memStore) injected(op string) (failure, bool) {
	m.calls[op]++
	f, ok := m.fail[op]
	if ok && m.calls[op] == f.nth {
		if f.err == nil {
			f.err = errors.New("injected failure")
		}
		return f, true
	}
	return failure{}, false
}

func (m *memStore) Deliveries(_ context.Context, id string) ([]Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.injected("deliveries"); ok {
		return nil, f.err
	}
	var out []Delivery
	for _, d := range m.deliveries {
		if d.ID == id {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *memStore) RecordDelivery(_ context.Context, d Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	op := "record_" + string(d.Status)
	f, failing := m.injected(op)
	if failing && !f.after {
		return f.err
	}
	m.deliveries = append(m.deliveries, d)
	if failing {
		return f.err
	}
	return nil
}

func (m *memStore) InsertEvents(_ context.Context, events []Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, failing := m.injected("insert")
	if failing && !f.after {
		return f.err
	}
	m.events = append(m.events, events...)
	if failing {
		return f.err
	}
	return nil
}

// distinct counts events once per (delivery id, event seq).
func (m *memStore) distinct() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[[2]any]struct{}{}
	for _, e := range m.events {
		seen[[2]any{e.DeliveryID, e.EventSeq}] = struct{}{}
	}
	return len(seen)
}

func (m *memStore) physical() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.events)
}

func (m *memStore) Summary(context.Context, Filter) (Summary, error) { return m.summary, m.err }

func (m *memStore) MinuteCounts(context.Context, Filter) ([]TimeBucket, error) { return nil, m.err }

func (m *memStore) TopDomains(context.Context, Filter, DomainGroup, int) ([]Ranked, error) {
	return nil, m.err
}
func (m *memStore) TopAccounts(context.Context, Filter, int) ([]Ranked, error) { return nil, m.err }
func (m *memStore) TopNodes(context.Context, Filter, int) ([]Ranked, error)    { return nil, m.err }
func (m *memStore) Ping(context.Context) error                                 { return nil }
func (m *memStore) Close() error                                               { return nil }

func (m *memStore) sortedEventKeys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for _, e := range m.events {
		keys = append(keys, e.NodeID+"|"+e.Account+"|"+e.Domain+"|"+e.RootDomain)
	}
	sort.Strings(keys)
	return keys
}

// testServer mounts the real handlers on a gin engine, like Butterfly does.
func testServer(t *testing.T, cfg *Config, store Store) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	NewHandlers(cfg, store, NewMetrics(prometheus.NewRegistry())).Mount(r)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func ingestClient(srv *httptest.Server, opts ...connect.ClientOption) accessv1connect.V2FlyAccessIngestServiceClient {
	return accessv1connect.NewV2FlyAccessIngestServiceClient(http.DefaultClient, srv.URL, opts...)
}

func queryClient(srv *httptest.Server, opts ...connect.ClientOption) accessv1connect.V2FlyAccessQueryServiceClient {
	return accessv1connect.NewV2FlyAccessQueryServiceClient(http.DefaultClient, srv.URL, opts...)
}

func requireCode(t *testing.T, err error, want connect.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %v error, got nil", want)
	}
	if got := connect.CodeOf(err); got != want {
		t.Fatalf("code = %v (%v), want %v", got, err, want)
	}
}
