// Command access-receiver-example queries the statistics service with the
// generated Connect client.
//
//	MU_ACCESS_QUERY_URL=http://localhost:8080 MU_ACCESS_QUERY_TOKEN=... \
//	  go run ./examples/access-receiver
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	accessv1 "github.com/icebase/mu/proto/access/v1"
	"github.com/icebase/mu/proto/access/v1/accessv1connect"
)

func main() {
	token := os.Getenv("MU_ACCESS_QUERY_TOKEN")
	client := accessv1connect.NewV2FlyAccessQueryServiceClient(http.DefaultClient, os.Getenv("MU_ACCESS_QUERY_URL"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	to := time.Now().UTC().Truncate(time.Hour)
	filter := &accessv1.AccessFilter{
		From: timestamppb.New(to.Add(-24 * time.Hour)),
		To:   timestamppb.New(to),
		// A backend maps its user/order UUID e-mail to the stored account:
		// "<uuid>@loxcloud.com" matches both VMess and "#vless" access.
		// Accounts: []string{"0b9c...@loxcloud.com"},
	}
	call := func(req connect.AnyRequest) {
		req.Header().Set("Authorization", "Bearer "+token)
	}

	summary := connect.NewRequest(&accessv1.GetSummaryRequest{Filter: filter})
	call(summary)
	s, err := client.GetSummary(ctx, summary)
	if err != nil {
		log.Fatalf("GetSummary: %v", err)
	}
	fmt.Printf("requests=%d domains=%d accounts=%d nodes=%d\n",
		s.Msg.GetRequestCount(), s.Msg.GetUniqueDomains(), s.Msg.GetUniqueAccounts(), s.Msg.GetActiveNodes())

	series := connect.NewRequest(&accessv1.GetTimeSeriesRequest{
		Filter: filter, Bucket: accessv1.Bucket_BUCKET_HOUR, Timezone: "Asia/Shanghai",
	})
	call(series)
	ts, err := client.GetTimeSeries(ctx, series)
	if err != nil {
		log.Fatalf("GetTimeSeries: %v", err)
	}
	for _, it := range ts.Msg.GetItems() {
		fmt.Printf("%s %d\n", it.GetBucketStart().AsTime().Format(time.RFC3339), it.GetRequestCount())
	}

	top := connect.NewRequest(&accessv1.ListTopDomainsRequest{
		Filter: filter, GroupBy: accessv1.DomainGroupBy_DOMAIN_GROUP_BY_ROOT_DOMAIN, Limit: 10,
	})
	call(top)
	d, err := client.ListTopDomains(ctx, top)
	if err != nil {
		log.Fatalf("ListTopDomains: %v", err)
	}
	for _, it := range d.Msg.GetItems() {
		fmt.Printf("%-40s %d\n", it.GetDomain(), it.GetRequestCount())
	}
}
