package accessreceiver

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	accessv1 "github.com/icebase/mu/proto/access/v1"
)

// IdempotencyHeader carries the delivery id.
const IdempotencyHeader = "Idempotency-Key"

// IngestHandler implements V2FlyAccessIngestService.
type IngestHandler struct {
	in *Ingestor
}

// NewIngestHandler wraps an Ingestor.
func NewIngestHandler(in *Ingestor) *IngestHandler { return &IngestHandler{in: in} }

// IngestLokiPush implements accessv1connect.V2FlyAccessIngestServiceHandler.
func (h *IngestHandler) IngestLokiPush(
	ctx context.Context, req *connect.Request[accessv1.IngestLokiPushRequest],
) (*connect.Response[accessv1.IngestLokiPushResponse], error) {

	batch, err := batchFromProto(req.Msg)
	if err != nil {
		h.in.metrics.observeIngest(IngestResult{}, err)
		return nil, err
	}
	res, err := h.in.Ingest(ctx, req.Header().Get(IdempotencyHeader), batch)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&accessv1.IngestLokiPushResponse{
		Duplicate:      res.Duplicate,
		AcceptedEvents: res.Accepted,
		SkippedEvents:  res.Skipped,
	}), nil
}

func batchFromProto(msg *accessv1.IngestLokiPushRequest) (Batch, error) {
	b := Batch{Streams: make([]Stream, 0, len(msg.GetStreams()))}
	for _, s := range msg.GetStreams() {
		entries := make([]Entry, 0, len(s.GetEntries()))
		for _, e := range s.GetEntries() {
			ts := e.GetTime()
			if ts == nil {
				return Batch{}, connect.NewError(connect.CodeInvalidArgument,
					errors.New("entry has no timestamp"))
			}
			ns, ok := checkLokiTime(ts.GetSeconds(), ts.GetNanos())
			if !ok {
				return Batch{}, connect.NewError(connect.CodeInvalidArgument,
					errors.New("entry timestamp out of range"))
			}
			entries = append(entries, Entry{TimeNano: ns, Line: e.GetLine()})
		}
		b.Streams = append(b.Streams, NewStream(s.GetLabels(), entries))
	}
	return b, nil
}
