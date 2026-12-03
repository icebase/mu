package accessreceiver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	accessv1 "github.com/icebase/mu/proto/access/v1"
	"github.com/icebase/mu/proto/access/v1/accessv1connect"
)

func bearer(token string) connect.ClientOption {
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+token)
			return next(ctx, req)
		}
	}))
}

func ingestRequest(id string, streams ...*accessv1.LokiStream) *connect.Request[accessv1.IngestLokiPushRequest] {
	req := connect.NewRequest(&accessv1.IngestLokiPushRequest{Streams: streams})
	if id != "" {
		req.Header().Set(IdempotencyHeader, id)
	}
	return req
}

func protoStream(node string, lines ...string) *accessv1.LokiStream {
	s := &accessv1.LokiStream{Labels: map[string]string{"service": "v2ray", "node_id": node}}
	for i, l := range lines {
		s.Entries = append(s.Entries, &accessv1.LokiEntry{Time: timestamppb.New(time.Unix(1796200000, int64(i))), Line: l})
	}
	return s
}

const accessLineSample = "2026/12/03 00:00:10 from tcp:1.2.3.4:5 accepted tcp:example.com:443 [a -> b] email: u@x.com"

func webhookPost(t *testing.T, srv *httptest.Server, token, id string, body []byte, mutate func(*http.Request)) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+WebhookPath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if id != "" {
		req.Header.Set(IdempotencyHeader, id)
	}
	if mutate != nil {
		mutate(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestConnectIngestAndTokenIsolation(t *testing.T) {
	store := newMemStore()
	srv := testServer(t, testConfig(t, nil), store)
	ctx := context.Background()

	// No credentials, the query token and a wrong token are all rejected.
	for name, c := range map[string]accessv1connect.V2FlyAccessIngestServiceClient{
		"none":        ingestClient(srv),
		"query token": ingestClient(srv, bearer(testQueryToken)),
		"wrong":       ingestClient(srv, bearer("not-the-token-0000000")),
	} {
		_, err := c.IngestLokiPush(ctx, ingestRequest("d1", protoStream("hk-1", accessLineSample)))
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s: code = %v, want Unauthenticated", name, connect.CodeOf(err))
		}
	}
	if store.physical() != 0 {
		t.Fatal("unauthenticated request wrote data")
	}

	// The ingest token cannot reach the query service.
	_, err := queryClient(srv, bearer(testIngestToken)).GetSummary(ctx, connect.NewRequest(&accessv1.GetSummaryRequest{}))
	requireCode(t, err, connect.CodeUnauthenticated)

	// The ingest token works on ingest.
	c := ingestClient(srv, bearer(testIngestToken))
	resp, err := c.IngestLokiPush(ctx, ingestRequest("d1", protoStream("hk-1", accessLineSample, "garbage")))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetDuplicate() || resp.Msg.GetAcceptedEvents() != 1 || resp.Msg.GetSkippedEvents()[SkipMalformed] != 1 {
		t.Fatalf("response = %v", resp.Msg)
	}
	resp, err = c.IngestLokiPush(ctx, ingestRequest("d1", protoStream("hk-1", accessLineSample, "garbage")))
	if err != nil || !resp.Msg.GetDuplicate() {
		t.Fatalf("replay = %v, %v", resp, err)
	}
	if store.physical() != 1 {
		t.Fatalf("rows = %d", store.physical())
	}

	// Errors.
	_, err = c.IngestLokiPush(ctx, ingestRequest("", protoStream("hk-1", accessLineSample)))
	requireCode(t, err, connect.CodeInvalidArgument)
	_, err = c.IngestLokiPush(ctx, ingestRequest("d1", protoStream("hk-1", accessLineSample)))
	requireCode(t, err, connect.CodeAlreadyExists)
	_, err = c.IngestLokiPush(ctx, ingestRequest("d2", protoStream("", accessLineSample)))
	requireCode(t, err, connect.CodeInvalidArgument)
	_, err = c.IngestLokiPush(ctx, ingestRequest("d2", protoStream("zz-unknown", accessLineSample)))
	requireCode(t, err, connect.CodeInvalidArgument)
	noTime := &accessv1.LokiStream{Labels: map[string]string{"node_id": "n"}, Entries: []*accessv1.LokiEntry{{Line: accessLineSample}}}
	_, err = c.IngestLokiPush(ctx, ingestRequest("d3", noTime))
	requireCode(t, err, connect.CodeInvalidArgument)
}

func TestConnectStorageFailureMapsToUnavailable(t *testing.T) {
	store := newMemStore()
	store.fail["insert"] = failure{nth: 1}
	srv := testServer(t, testConfig(t, nil), store)
	c := ingestClient(srv, bearer(testIngestToken))
	_, err := c.IngestLokiPush(context.Background(), ingestRequest("d1", protoStream("hk-1", accessLineSample)))
	requireCode(t, err, connect.CodeUnavailable)
	if strings.Contains(err.Error(), "injected") {
		t.Fatal("storage error detail leaked")
	}
	if _, err := c.IngestLokiPush(context.Background(), ingestRequest("d1", protoStream("hk-1", accessLineSample))); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

func TestConnectRequestLimits(t *testing.T) {
	srv := testServer(t, testConfig(t, func(c *Config) { c.Access.MaxBodyBytes = 512; c.Access.MaxEntries = 3 }), newMemStore())
	c := ingestClient(srv, bearer(testIngestToken))
	_, err := c.IngestLokiPush(context.Background(),
		ingestRequest("d1", protoStream("hk-1", accessLineSample, accessLineSample, accessLineSample, accessLineSample)))
	requireCode(t, err, connect.CodeResourceExhausted)

	big := strings.Repeat("x", 2048)
	_, err = c.IngestLokiPush(context.Background(), ingestRequest("d2", protoStream("hk-1", big)))
	requireCode(t, err, connect.CodeResourceExhausted)
}

func TestWebhook(t *testing.T) {
	store := newMemStore()
	srv := testServer(t, testConfig(t, nil), store)
	body := readFixture(t, "loki_push.json")

	t.Run("accepted then repeated", func(t *testing.T) {
		resp := webhookPost(t, srv, testIngestToken, "w1", body, nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		resp = webhookPost(t, srv, testIngestToken, "w1", body, nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("replay status = %d", resp.StatusCode)
		}
		if store.physical() != fixtureEvents {
			t.Fatalf("rows = %d", store.physical())
		}
	})

	t.Run("same id with reordered label keys is the same payload", func(t *testing.T) {
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		// Re-marshalled: Go sorts map keys, the fixture order differs.
		reencoded, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		resp := webhookPost(t, srv, testIngestToken, "w1", reencoded, nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		if store.physical() != fixtureEvents {
			t.Fatalf("rows = %d", store.physical())
		}
	})

	t.Run("same id different payload", func(t *testing.T) {
		other := bytes.Replace(body, []byte("1796200000000000001"), []byte("1796200000000000099"), 1)
		resp := webhookPost(t, srv, testIngestToken, "w1", other, nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("status = %d, want 409", resp.StatusCode)
		}
	})

	t.Run("shares idempotency state with the Connect handler", func(t *testing.T) {
		// Webhook first, then the same payload over Connect: a duplicate.
		c := ingestClient(srv, bearer(testIngestToken))
		batch := fixtureBatch(t)
		req := &accessv1.IngestLokiPushRequest{}
		for _, s := range batch.Streams {
			ps := &accessv1.LokiStream{Labels: map[string]string{}}
			for _, l := range s.Labels {
				ps.Labels[l.Key] = l.Value
			}
			for _, e := range s.Entries {
				ps.Entries = append(ps.Entries, &accessv1.LokiEntry{Time: timestamppb.New(time.Unix(0, e.TimeNano)), Line: e.Line})
			}
			req.Streams = append(req.Streams, ps)
		}
		creq := connect.NewRequest(req)
		creq.Header().Set(IdempotencyHeader, "w1")
		resp, err := c.IngestLokiPush(context.Background(), creq)
		if err != nil {
			t.Fatal(err)
		}
		if !resp.Msg.GetDuplicate() {
			t.Fatal("Connect replay of a webhook delivery must be a duplicate")
		}
		if store.physical() != fixtureEvents {
			t.Fatalf("rows = %d", store.physical())
		}
	})

	t.Run("and the other way round", func(t *testing.T) {
		c := ingestClient(srv, bearer(testIngestToken))
		if _, err := c.IngestLokiPush(context.Background(), ingestRequest("c1", protoStream("hk-1", accessLineSample))); err != nil {
			t.Fatal(err)
		}
		webhook := `{"streams":[{"stream":{"node_id":"hk-1","service":"v2ray"},"values":[["1796200000000000000","` +
			accessLineSample + `"]]}]}`
		// The Connect request used time.Unix(1796200000, 0) = same ns.
		resp := webhookPost(t, srv, testIngestToken, "c1", []byte(webhook), nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d", resp.StatusCode)
		}
		var rows int
		for _, e := range store.events {
			if e.DeliveryID == "c1" {
				rows++
			}
		}
		if rows != 1 {
			t.Fatalf("c1 rows = %d, want 1", rows)
		}
	})
}

func TestWebhookErrors(t *testing.T) {
	store := newMemStore()
	srv := testServer(t, testConfig(t, func(c *Config) { c.Access.MaxBodyBytes = 1024; c.Access.MaxEntries = 2 }), store)
	good := `{"streams":[{"stream":{"node_id":"hk-1"},"values":[["1796200000000000000","` + accessLineSample + `"]]}]}`

	tests := []struct {
		name   string
		token  string
		id     string
		body   string
		mutate func(*http.Request)
		want   int
	}{
		{"no token", "", "i", good, nil, http.StatusUnauthorized},
		{"query token", testQueryToken, "i", good, nil, http.StatusUnauthorized},
		{"wrong content type", testIngestToken, "i", good, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusBadRequest},
		{"missing idempotency key", testIngestToken, "", good, nil, http.StatusBadRequest},
		{"invalid json", testIngestToken, "i", `{"streams":`, nil, http.StatusBadRequest},
		{"empty streams", testIngestToken, "i", `{"streams":[]}`, nil, http.StatusBadRequest},
		{"bad value shape", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"n"},"values":[["1"]]}]}`, nil, http.StatusBadRequest},
		{"bad timestamp", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"n"},"values":[["abc","x"]]}]}`, nil, http.StatusBadRequest},
		{"numeric timestamp", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"n"},"values":[[1,"x"]]}]}`, nil, http.StatusBadRequest},
		{"unknown node", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"zz"},"values":[["1","x"]]}]}`, nil, http.StatusBadRequest},
		{"null log line", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"hk-1"},"values":[["1",null]]}]}`, nil, http.StatusBadRequest},
		{"extra array field", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"hk-1"},"values":[["1","x",{},{}]]}]}`, nil, http.StatusBadRequest},
		{"unknown node (no label)", testIngestToken, "i", `{"streams":[{"stream":{"service":"v2ray"},"values":[["1","x"]]}]}`, nil, http.StatusBadRequest},
		{"body too large", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"n"},"values":[["1","` + strings.Repeat("x", 2048) + `"]]}]}`, nil, http.StatusRequestEntityTooLarge},
		{"too many entries", testIngestToken, "i", `{"streams":[{"stream":{"node_id":"n"},"values":[["1","a"],["2","b"],["3","c"]]}]}`, nil, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := webhookPost(t, srv, tt.token, tt.id, []byte(tt.body), tt.mutate)
			if resp.StatusCode != tt.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.want)
			}
		})
	}
	if store.physical() != 0 || len(store.deliveries) != 0 {
		t.Fatal("rejected requests must not write")
	}

	// A structured-metadata third element is accepted and ignored.
	withMeta := `{"streams":[{"stream":{"node_id":"hk-1"},"values":[["1796200000000000000","` + accessLineSample + `",{"a":"b"}]]}]}`
	if resp := webhookPost(t, srv, testIngestToken, "meta", []byte(withMeta), nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("structured metadata: status = %d", resp.StatusCode)
	}

	// Transient storage failure -> 503, then the same id succeeds.
	store.fail["insert"] = failure{nth: store.calls["insert"] + 1}
	resp := webhookPost(t, srv, testIngestToken, "retry", []byte(good), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	resp = webhookPost(t, srv, testIngestToken, "retry", []byte(good), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("retry status = %d", resp.StatusCode)
	}
}

// The raw HTTP examples in docs/access-receiver.md and
// examples/access-receiver/connect-json.sh.
func TestConnectJSONExamples(t *testing.T) {
	store := newMemStore()
	srv := testServer(t, testConfig(t, nil), store)
	line := "2026/12/02 16:00:10 from tcp:1.2.3.4:5555 accepted tcp:www.google.com:443 [in -> direct] email: u1@loxcloud.com#vless"

	post := func(path, token, id, body string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		if id != "" {
			req.Header.Set(IdempotencyHeader, id)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	connectBody := `{"streams":[{"labels":{"service":"v2ray","node_id":"hk-1"},"entries":[{"time":"2026-12-02T08:00:00.000000001Z","line":"` + line + `"}]}]}`
	code, out := post("/access.v1.V2FlyAccessIngestService/IngestLokiPush", testIngestToken, "example-delivery-1", connectBody)
	if code != http.StatusOK || !strings.Contains(out, `"acceptedEvents":"1"`) {
		t.Fatalf("ingest: %d %s", code, out)
	}
	code, out = post("/access.v1.V2FlyAccessIngestService/IngestLokiPush", testIngestToken, "example-delivery-1", connectBody)
	if code != http.StatusOK || !strings.Contains(out, `"duplicate":true`) {
		t.Fatalf("replay: %d %s", code, out)
	}
	// The webhook example carries the same payload, so it is the same delivery.
	hook := `{"streams":[{"stream":{"service":"v2ray","node_id":"hk-1"},"values":[["1796198400000000001","` + line + `"]]}]}`
	if code, out = post(WebhookPath, testIngestToken, "example-delivery-1", hook); code != http.StatusNoContent {
		t.Fatalf("webhook: %d %s", code, out)
	}
	if store.physical() != 1 {
		t.Fatalf("rows = %d", store.physical())
	}

	// Wrong token: Connect JSON error body with HTTP 401.
	code, out = post("/access.v1.V2FlyAccessQueryService/GetSummary", testIngestToken, "",
		`{"filter":{"from":"2026-12-02T00:00:00Z","to":"2026-12-03T00:00:00Z"}}`)
	if code != http.StatusUnauthorized || !strings.Contains(out, `"unauthenticated"`) {
		t.Fatalf("query with ingest token: %d %s", code, out)
	}
	code, out = post("/access.v1.V2FlyAccessQueryService/GetSummary", testQueryToken, "",
		`{"filter":{"from":"2026-12-02T00:00:00Z","to":"2026-12-03T00:00:00Z","accounts":["u1@loxcloud.com"]}}`)
	if code != http.StatusOK {
		t.Fatalf("summary: %d %s", code, out)
	}
	code, out = post("/access.v1.V2FlyAccessQueryService/GetTimeSeries", testQueryToken, "",
		`{"filter":{"from":"2026-12-02T00:00:00Z","to":"2026-12-03T00:00:00Z"},"bucket":"BUCKET_HOUR","timezone":"Asia/Shanghai"}`)
	if code != http.StatusOK || !strings.Contains(out, `"timezone":"Asia/Shanghai"`) {
		t.Fatalf("time series: %d %s", code, out)
	}
	code, out = post("/access.v1.V2FlyAccessQueryService/GetSummary", testQueryToken, "", `{"filter":{}}`)
	if code != http.StatusBadRequest || !strings.Contains(out, `"invalid_argument"`) {
		t.Fatalf("bad filter: %d %s", code, out)
	}
}
