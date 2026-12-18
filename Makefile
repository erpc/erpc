.PHONY: help
help:
	@echo
	@echo "Usage: make [command]"
	@echo
	@echo "Commands:"
	@echo " build                         Build the eRPC server + simulator"
	@echo " fmt                           Format source code"
	@echo " test                          Run unit tests"
	@echo " test-realworld                Run the chain tracker real-world suite, every tier (eRPC pods, redis-server); REALWORLD_LOADED_HOST=1 starts at any host load, REALWORLD_RACE=1 builds pods with -race"
	@echo " test-realworld-long           Run only the real-world suite's long tier (C17, ~40 min)"
	@echo " verify-fast                   Build, vet, -race every package, chaos once, real-world fast tier; prints a pass/fail table (VERIFY_DIR=<dir> for logs)"
	@echo
	@echo " run-k6                        Run k6 tests"
	@echo " run-pprof                     Run the eRPC server with pprof"
	@echo " run-fake-rpcs                 Run fake RPCs"
	@echo " run-simulator                 Run the eRPC traffic simulator (http://127.0.0.1:8080)"
	@echo " up                            Up docker services"
	@echo " down                          Down docker services"
	@echo " fmt                           Format source code"
	@echo " docker-build                  Build docker image. Arg: platform=linux/amd64 (default) or platform=linux/arm64"
	@echo " docker-run                    Run docker image. Arg: platform=linux/amd64 (default) or platform=linux/arm64"

.PHONY: setup
setup:
	@go mod tidy

.PHONY: run
run:
	@go run ./cmd/erpc/main.go

.PHONY: run-pprof
run-pprof:
	@go run ./cmd/erpc/main.go ./cmd/erpc/pprof.go

.PHONY: run-fake-rpcs
run-fake-rpcs:
	@go run ./test/cmd/main.go

.PHONY: run-k6-evm-tip-of-chain
run-k6-evm-tip-of-chain:
	@k6 run --insecure-skip-tls-verify ./test/k6/evm-tip-of-chain.js

.PHONY: run-k6-evm-historical-randomized
run-k6-evm-historical-randomized:
	@k6 run --insecure-skip-tls-verify --summary-export=summary.json ./test/k6/evm-historical-randomized.js

.PHONY: build
build:
	@CGO_ENABLED=0 go build -ldflags="-w -s" -o ./bin/erpc-server ./cmd/erpc/main.go
	@CGO_ENABLED=0 go build -ldflags="-w -s" -tags pprof -o ./bin/erpc-server-pprof ./cmd/erpc/*.go
	@CGO_ENABLED=0 go build -ldflags="-w -s" -o ./bin/erpc-simulator ./cmd/erpc-simulator

.PHONY: run-simulator
run-simulator:
	@go run ./cmd/erpc-simulator

.PHONY: test
test:
	@go clean -testcache
	@go test ./cmd/... -count 1 -parallel 1
	@go test $$(ls -d */ | grep -v "cmd/" | grep -v "test/" | awk '{print "./" $$1 "..."}') -covermode=atomic -v -race -count 1 -parallel 1 -timeout 30m -failfast=false

# COVER_DIR=<dir> makes test-fast write one coverage profile per test process
# into <dir>; -coverpkg counts lines any test reaches, not only its own package.
ifdef COVER_DIR
COVER_FLAGS := -cover -covermode=atomic -coverpkg=./...
cover_out = -coverprofile=$(COVER_DIR)/$(1).out
cover_bin = -test.coverprofile=$(COVER_DIR)/$(1).out
endif

ERPC_TEST_SHARDS ?= 8

.PHONY: test-fast
test-fast:
	@go clean -testcache
	@$(if $(COVER_DIR),mkdir -p $(COVER_DIR))
	@go test ./cmd/... -count 1 -parallel 1 -v $(COVER_FLAGS) $(call cover_out,cmd)
	@# Compile erpc test binary once
	@go test -c -o /tmp/erpc.test $(COVER_FLAGS) ./erpc
	@# Run erpc shards in parallel (each process has isolated gock state).
	@# DSL shard (requires OpenAI API key, non-blocking).
	@/tmp/erpc.test -test.v -test.timeout 5m -test.run "^TestConsensusPolicy_DSL" || true &
	@# Isolate only tests with distinct runtime or environment constraints:
	@# - SHARD_CONTAINER_CACHE: testcontainers-backed DynamoDB/Redis tests whose
	@#   duration is dominated by Docker pull + JVM startup (15m headroom).
	@# - SHARD_CHAOS: 11-seed live chain feed chaos test (~3.5m on its own).
	@# - TestConsensusPolicy_DSL (above) and TestHttp_ (load-sensitive, below).
	@# All remaining ./erpc tests are discovered from the compiled binary via
	@# -test.list, sorted, and dealt round-robin across ERPC_TEST_SHARDS shards
	@# so new tests distribute automatically without an unbounded catch-all or
	@# hand-maintained regexes drifting out of sync.
	@bash -c '\
	  SHARDS=$(ERPC_TEST_SHARDS); \
	  if ! [ "$$SHARDS" -ge 1 ] 2>/dev/null; then echo "ERPC_TEST_SHARDS must be >= 1" >&2; exit 1; fi; \
	  SHARD_CONTAINER_CACHE="^TestEvmJsonRpcCache_(DynamoDB|Redis)$$"; \
	  SHARD_CHAOS="^TestChainFeed_ConvergesUnderFaults$$"; \
	  ISOLATED="^TestConsensusPolicy_DSL|^TestHttp_|$$SHARD_CONTAINER_CACHE|$$SHARD_CHAOS"; \
	  TESTS=$$(/tmp/erpc.test -test.list "^Test" | grep -E "^Test" | grep -Ev "$$ISOLATED" | LC_ALL=C sort); \
	  if [ -z "$$TESTS" ]; then echo "no ./erpc tests discovered" >&2; exit 1; fi; \
	  pids=(); \
	  /tmp/erpc.test -test.v -test.timeout 15m -test.run "$$SHARD_CONTAINER_CACHE" $(call cover_bin,erpc-container-cache) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_CHAOS" $(call cover_bin,erpc-chaos) & pids+=($$!); \
	  i=0; \
	  while [ "$$i" -lt "$$SHARDS" ]; do \
	    pat=$$(printf "%s\n" "$$TESTS" | awk -v n="$$SHARDS" -v idx="$$i" '\''((NR - 1) % n) == idx { printf "%s%s", sep, $$0; sep="|" }'\''); \
	    if [ -n "$$pat" ]; then \
	      /tmp/erpc.test -test.v -test.timeout 10m -test.parallel 4 -test.run "^($$pat)$$" $(call cover_bin,erpc-shard-$$i) & pids+=($$!); \
	    fi; \
	    i=$$((i + 1)); \
	  done; \
	  fail=0; for pid in "$${pids[@]}"; do wait "$$pid" || fail=1; done; \
	  exit $$fail'
	@# TestHttp_ tests run after parallel shards (sensitive to system load, only ~5s)
	@/tmp/erpc.test -test.v -test.timeout 5m -test.run "^TestHttp_" $(call cover_bin,erpc-http)
	@# Run all other (non-erpc) packages normally
	@go test $$(ls -d */ | grep -v "cmd/" | grep -v "test/" | grep -v "erpc/" | awk '{print "./" $$1 "..."}') -count 1 -parallel 4 -v -timeout 30m -failfast=false $(COVER_FLAGS) $(call cover_out,packages)

.PHONY: test-race
test-race:
	@go clean -testcache
	@go test ./cmd/... -count 5 -parallel 5 -v -race
	@go test $$(ls -d */ | grep -v "cmd/" | grep -v "test/" | awk '{print "./" $$1 "..."}') -count 15 -parallel 15 -v -timeout 30m -race

.PHONY: test-realworld
test-realworld:
	@go test ./test/realworld/... -count=1 -v -timeout 60m

.PHONY: test-realworld-long
test-realworld-long:
	@REALWORLD_TIER=long go test ./test/realworld/... -count=1 -v -timeout 60m

.PHONY: verify-fast
verify-fast:
	@./scripts/verify-fast.sh

.PHONY: bench
bench:
	@go test -run=^$$ -bench=. -benchmem -count=8 -v ./...

.PHONY: coverage
coverage:
	@go clean -testcache
	@go test -coverprofile=coverage.txt -covermode=atomic $$(ls -d */ | grep -v "cmd/" | grep -v "test/" | awk '{print "./" $$1 "..."}')
	@go tool cover -html=coverage.txt

.PHONY: up
up:
	@docker compose up -d --force-recreate --build --remove-orphans

.PHONY: down
down:
	@docker compose down --volumes

.PHONY: fmt
fmt:
	@go fmt ./...

.PHONY: docker-build
docker-build:
	$(eval platform ?= linux/amd64)
	@docker build -t local/erpc-server --platform $(platform) --build-arg VERSION=local --build-arg COMMIT_SHA=$$(git rev-parse --short HEAD) .

.PHONY: docker-run
docker-run:
	$(eval platform ?= linux/amd64)
	@docker run --rm -it --platform $(platform) -p 4000:4000 -p 4001:4001 -v $(PWD)/erpc.yaml:/erpc.yaml local/erpc-server /erpc-server --config /erpc.yaml

.DEFAULT_GOAL := help
