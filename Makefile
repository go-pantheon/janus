GOCMD=GO111MODULE=on CGO_ENABLED=0 go
GOBUILD=${GOCMD} build

.PHONY: init
# Install repository hooks with the existing toolchain
init:
	python3 -B tools/quality.py install

.PHONY: install-generators
# Download and install optional code generation tools
install-generators:
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.6
	go install github.com/envoyproxy/protoc-gen-validate@v1.3.3
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest
	go install github.com/go-kratos/kratos/cmd/protoc-gen-go-http/v3@v3.0.0-20260626125723-668db92c2c00
	go install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-openapiv2@v2.27.1
	go install github.com/go-kratos/kratos/cmd/protoc-gen-go-errors/v3@v3.0.0-20260626125723-668db92c2c00

.PHONY: generate
# Generate all
generate: proto api wire

.PHONY: version
# Show the generated version
version:
	@find app -type d -depth 1 -print | xargs -L 1 bash -c 'echo "version: $$0" && cd "$$0" && $(MAKE) version'

.PHONY: wire
# Generate wire
wire:
	@mkdir -p bin
	GOWORK=off go build -mod=readonly -modfile=tools/wire.mod -o bin/wire github.com/google/wire/cmd/wire
	GOWORK=off ./bin/wire $(or $(WIRE_TARGET),./app/*/cmd/server)

.PHONY: proto
# Generate internal proto pb.go files.
proto:
	buf generate

.PHONY: api
# Generate api/client and api/server pb.go files.
api:
	python3 -B ../roma/tools/packet.py --client janus
	python3 -B ../roma/tools/packet.py --server janus

.PHONY: build
# Build app execute file. Use app=app_name to build specific service.
build:
	@if [ -z "$(app)" ]; then \
		find app -type d -depth 1 -print | xargs -L 1 bash -c 'echo "build: $$0" && cd "$$0" && $(MAKE) build'; \
	else \
		echo "build: app/$(app)" && cd app/$(app) && $(MAKE) build; \
	fi

.PHONY: run
# Start all project services and tail log.
run: start log

.PHONY: start
# Start all app services. Use app=app_name to start specific service.
start: stop build
	@if [ -z "$(app)" ]; then \
		find app -type d -depth 1 -print | xargs -L 1 bash -c 'echo "start: $$0" && cd "$$0" && $(MAKE) start'; \
	else \
		echo "start: app/$(app)" && cd app/$(app) && $(MAKE) start; \
	fi

.PHONY: stop
# Stop all app services. Use app=app_name to stop specific service.
stop:
	@if [ -z "$(app)" ]; then \
		find app -type d -depth 1 -print | xargs -L 1 bash -c 'echo "stop: $$0" && cd "$$0" && $(MAKE) stop'; \
	else \
		echo "stop: app/$(app)" && cd app/$(app) && $(MAKE) stop; \
	fi

.PHONY: log
# Tail app service log file
log:
	echo "log: app/gate" && cd app/gate && tail -20f bin/debug.log

.PHONY: test
# Run tests and show coverage.
test:
	go test -race -cover ./...

.PHONY: vet
# Run go vet.
vet:
	go vet ./...

.PHONY: license-check
license-check: export GOPROXY := off
license-check: export GONOPROXY := none
license-check: export GOTOOLCHAIN := local
# Check dependency licenses using the local module cache
license-check:
	python3 -B tools/quality.py licenses

.PHONY: license-report
# Generate local license reports
license-report:
	./.hack/licenses-generate

.PHONY: lint
# Run lint.
lint:
	golangci-lint run ./...

# Show help
help:
	@echo ''
	@echo 'Usage:'
	@echo ' make [target]'
	@echo ''
	@echo 'Targets:'
	@awk '/^[a-zA-Z\-\_0-9]+:/ { \
	helpMessage = match(lastLine, /^# (.*)/); \
		if (helpMessage) { \
			helpCommand = substr($$1, 0, index($$1, ":")-1); \
			helpMessage = substr(lastLine, RSTART + 2, RLENGTH); \
			printf "\033[36m%-22s\033[0m %s\n", helpCommand,helpMessage; \
		} \
	} \
	{ lastLine = $$0 }' $(MAKEFILE_LIST)

.DEFAULT_GOAL := help
