package mu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	pb "github.com/icebase/mu/proto/v1"
	"github.com/twitchtv/twirp"
	"google.golang.org/protobuf/proto"
)

type v2flyAccessReceiver struct {
	requests chan *pb.ReportV2FlyAccessRequest
}

func (receiver *v2flyAccessReceiver) ReportV2FlyAccess(_ context.Context, req *pb.ReportV2FlyAccessRequest) (*pb.ReportV2FlyAccessResponse, error) {
	receiver.requests <- req
	return &pb.ReportV2FlyAccessResponse{}, nil
}

func TestReportV2FlyAccess(t *testing.T) {
	receiver := &v2flyAccessReceiver{requests: make(chan *pb.ReportV2FlyAccessRequest, 1)}
	handler := pb.NewV2FlyAccessServiceServer(receiver, twirp.WithServerPathPrefix(""))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(TokenHeader) != "test-token" || r.URL.Path != "/v1.V2FlyAccessService/ReportV2FlyAccess" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	request := &pb.ReportV2FlyAccessRequest{
		NodeId:  "caller-node",
		BatchId: "batch-1",
		Events: []*pb.V2FlyAccessEvent{{
			AcceptedAtUnixMillis: 1796138400000,
			BackendEmail:         "user#vless",
			DestinationDomain:    "example.test",
			UplinkBytes:          proto.Uint64(0),
		}},
	}
	client := NewClient(server.URL, "test-token", "configured-node")
	if _, err := client.ReportV2FlyAccess(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	if request.GetNodeId() != "caller-node" {
		t.Fatal("reporting mutated the caller's request")
	}
	want := proto.CloneOf(request)
	want.NodeId = "configured-node"
	if received := <-receiver.requests; !proto.Equal(received, want) {
		t.Fatalf("reported batch = %v, want %v", received, want)
	}
}
