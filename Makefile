.DEFAULT_GOAL := build

APP_NAME=mu
APP_CMD_DIR=cmd/$(APP_NAME)
APP_BINARY=bin/$(APP_NAME)
APP_BINARY_UNIX=bin/$(APP_NAME)_unix_amd64
SS_SERVER_BINARY=bin/ss-server

all: build

.PHONY: test
test: ## test
	go test -v ./...


.PHONY: build
build: ## build
	CGO_ENABLED=0 go build -o $(APP_BINARY) -v cmd/$(APP_NAME)/main.go

.PHONY: build-ss-server
build-ss-server: ## build the Shadowsocks 2022 multi-user server
	CGO_ENABLED=0 go build -o $(SS_SERVER_BINARY) -v ./cmd/ss-server

ACCESS_RECEIVER_BINARY=bin/mu-access-receiver

.PHONY: build-access-receiver
build-access-receiver: ## build the V2Fly access log receiver
	CGO_ENABLED=0 go build -o $(ACCESS_RECEIVER_BINARY) -v ./cmd/mu-access-receiver

.PHONY: proto-access
proto-access: ## regenerate the access/v1 Go code (needs buf and network access to buf.build)
	buf generate --template buf.gen.access.yaml --path access

.PHONY: test-access
test-access: ## run the access receiver tests; set MU_ACCESS_TEST_CLICKHOUSE_ADDR to include the ClickHouse tests
	go test -race -count=1 ./internal/accessreceiver/...
