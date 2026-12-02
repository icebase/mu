// Command mu-access-receiver receives V2Fly access logs forwarded by the Loki
// Gateway, stores domain access events in ClickHouse and serves statistics
// over ConnectRPC. See docs/access-receiver.md.
package main

import (
	"butterfly.orx.me/core"

	"github.com/icebase/mu/internal/accessreceiver"
)

func main() {
	// Run loads and validates the configuration, opens ClickHouse, mounts the
	// handlers, serves until SIGINT/SIGTERM, then drains and closes ClickHouse.
	core.New(accessreceiver.NewService().AppConfig()).Run()
}
