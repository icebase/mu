package mu

import (
	"context"

	pb "github.com/icebase/mu/proto/v1"
)

var _ pb.V2FlyAccessService = (*Client)(nil)

func (c *Client) ReportV2FlyAccess(ctx context.Context, req *pb.ReportV2FlyAccessRequest) (*pb.ReportV2FlyAccessResponse, error) {
	batch := &pb.ReportV2FlyAccessRequest{
		NodeId:  c.nodeID,
		BatchId: req.GetBatchId(),
		Events:  req.GetEvents(),
	}
	var response *pb.ReportV2FlyAccessResponse
	err := c.call(ctx, "ReportV2FlyAccess", "report V2Fly access events", func(ctx context.Context) (err error) {
		response, err = c.v2flyAccess.ReportV2FlyAccess(ctx, batch)
		return err
	})
	return response, err
}
