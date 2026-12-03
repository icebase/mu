package accessreceiver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
)

// WebhookPath is the Loki Gateway webhook route (KON-178 contract).
const WebhookPath = "/internal/v1/loki/v2fly"

// lokiPush is the Loki push JSON body. Each value is
// [ "<unix ns>", "<line>", { optional structured metadata } ].
type lokiPush struct {
	Streams []struct {
		Stream map[string]string   `json:"stream"`
		Values [][]json.RawMessage `json:"values"`
	} `json:"streams"`
}

// WebhookHandler adapts the Loki JSON webhook to the shared Ingestor.
type WebhookHandler struct {
	in    *Ingestor
	token string
	// maxBody caps the request body.
	maxBody int64
}

// NewWebhookHandler builds the adapter.
func NewWebhookHandler(in *Ingestor, token string, maxBody int64) *WebhookHandler {
	return &WebhookHandler{in: in, token: token, maxBody: maxBody}
}

// Handle serves POST WebhookPath.
//
// Responses: 204 on success (including a repeated delivery), 400 invalid
// envelope / unknown node, 401 bad credentials, 409 same id with a different
// payload, 413 body or batch too large, 503 transient storage failure.
func (h *WebhookHandler) Handle(c *gin.Context) {
	if !CheckBearer(c.GetHeader("Authorization"), h.token) {
		h.fail(c, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid credentials")), false)
		return
	}
	mt, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mt != "application/json" {
		h.fail(c, connect.NewError(connect.CodeInvalidArgument, errors.New("Content-Type must be application/json")), true)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, h.maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			h.fail(c, connect.NewError(connect.CodeResourceExhausted, errors.New("request body too large")), true)
		} else {
			h.fail(c, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot read request body")), true)
		}
		return
	}
	batch, err := ParseLokiPush(body)
	if err != nil {
		h.fail(c, err, true)
		return
	}
	if _, err := h.in.Ingest(c.Request.Context(), c.GetHeader(IdempotencyHeader), batch); err != nil {
		h.fail(c, err, false)
		return
	}
	c.Status(http.StatusNoContent)
}

// fail writes the error. observe records invalid requests that never reached
// the Ingestor (which records its own results).
func (h *WebhookHandler) fail(c *gin.Context, err error, observe bool) {
	if observe {
		h.in.metrics.observeIngest(IngestResult{}, err)
	}
	status := HTTPStatus(err)
	var msg string
	var ce *connect.Error
	if errors.As(err, &ce) {
		msg = ce.Message()
	}
	c.JSON(status, gin.H{"error": msg})
}

// HTTPStatus maps a Connect error to the webhook status code.
func HTTPStatus(err error) int {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return http.StatusInternalServerError
	}
	switch ce.Code() {
	case connect.CodeInvalidArgument:
		return http.StatusBadRequest
	case connect.CodeUnauthenticated:
		return http.StatusUnauthorized
	case connect.CodeResourceExhausted:
		return http.StatusRequestEntityTooLarge
	case connect.CodeAlreadyExists:
		return http.StatusConflict
	case connect.CodeUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// ParseLokiPush converts a Loki push JSON body into the canonical Batch.
func ParseLokiPush(body []byte) (Batch, error) {
	var push lokiPush
	if err := json.Unmarshal(body, &push); err != nil {
		return Batch{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid JSON body"))
	}
	b := Batch{Streams: make([]Stream, 0, len(push.Streams))}
	for si, s := range push.Streams {
		entries := make([]Entry, 0, len(s.Values))
		for vi, v := range s.Values {
			e, err := parseLokiValue(v)
			if err != nil {
				return Batch{}, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("streams[%d].values[%d]: %w", si, vi, err))
			}
			entries = append(entries, e)
		}
		b.Streams = append(b.Streams, NewStream(s.Stream, entries))
	}
	return b, nil
}

func parseLokiValue(v []json.RawMessage) (Entry, error) {
	const (
		minFields = 2 // [timestamp, line]
		maxFields = 3 // [timestamp, line, structured metadata]
	)
	if len(v) < minFields || len(v) > maxFields {
		return Entry{}, errors.New("expected [timestamp, line] with optional structured metadata")
	}
	tsStr, ok := jsonString(v[0])
	if !ok {
		return Entry{}, errors.New("timestamp must be a string of nanoseconds")
	}
	ns, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || ns < 0 {
		return Entry{}, errors.New("timestamp must be non-negative nanoseconds since the epoch")
	}
	line, ok := jsonString(v[1])
	if !ok {
		return Entry{}, errors.New("line must be a string")
	}
	if len(v) == maxFields && !jsonObject(v[2]) {
		return Entry{}, errors.New("structured metadata must be an object")
	}
	return Entry{TimeNano: ns, Line: line}, nil
}

// jsonString decodes a JSON string; null, numbers and the rest are not strings.
func jsonString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func jsonObject(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '{' && json.Valid(raw)
}
