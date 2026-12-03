// Package clickhousesql embeds the ClickHouse DDL of mu-access-receiver.
package clickhousesql

import _ "embed"

// Schema is the DDL template. ${EVENT_RETENTION_DAYS} and
// ${DELIVERY_RETENTION_DAYS} must be substituted before it is executed.
//
//go:embed v2fly_access.sql
var Schema string
