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

.PHONY: test-fast
test-fast:
	@go clean -testcache
	@$(if $(COVER_DIR),mkdir -p $(COVER_DIR))
	@go test ./cmd/... -count 1 -parallel 1 -v $(COVER_FLAGS) $(call cover_out,cmd)
	@# Compile erpc test binary once
	@go test -c -o /tmp/erpc.test $(COVER_FLAGS) ./erpc
	@# Run erpc shards in parallel (each process has isolated gock state)
	@# DSL shard (requires OpenAI API key, non-blocking)
	@/tmp/erpc.test -test.v -test.timeout 5m -test.run "^TestConsensusPolicy_DSL" || true &
	@# Named shards run in parallel (each process has isolated gock state)
	@# Shard definitions are only for the known-slow test groups.
	@# The catch-all shard picks up any new/unassigned tests: its skip list is
	@# composed from the shard regexes themselves (plus the two standalone
	@# phases) so the shards and the skip can never drift apart. A previous
	@# hand-maintained prefix list skipped MORE than the shards ran — e.g. all
	@# of TestNetwork_* was skipped while SHARD_NETWORK only ran an enumerated
	@# subset — so any test under a skipped prefix but outside a shard ran
	@# NOWHERE in CI (which is how a deterministically-failing test merged).
	@# SHARD_CONTAINER_CACHE isolates the testcontainers-backed cache tests:
	@# their duration is dominated by docker (image pull + dynamodb-local JVM
	@# startup) and swings from ~15s to 9m+ on degraded runners. In the serial
	@# catch-all that variance ate the entire 10m process budget and starved
	@# every test scheduled after them; in a dedicated shard with extra
	@# headroom it can't take anyone else down.
	@# SHARD_CHAOS isolates the chain feed chaos test: 11 seeds of a live
	@# 200 ms chain, ~3.5 min by design (up to 150 block times a seed), a third
	@# of the catch-all's 10m budget on its own. SHARD_CHAIN_TRACKER holds the
	@# chain tracker's network-level groups (~6.5 min together). SHARD_SVM and
	@# SHARD_VIRTUAL_FILTERS isolate the growing Solana (~1.6 min) and virtual
	@# filter (~1.9 min) integration suites (and SHARD_INTEGRITY takes
	@# TestResultPresence_, ~0.8 min) so the catch-all stays ~7 min, inside its
	@# 10m budget with loaded-runner headroom.
	@bash -c '\
	  SHARD_CONSENSUS="^(TestConsensusPolicy$$|TestConsensusGoroutine|TestConsensusSelectsLargest|TestInterpolation_)"; \
	  SHARD_NETWORK="^(TestNetwork_Forward$$|TestNetwork_(SelectionScenarios|InFlightRequests|SkippingUpstreams|EvmGetLogs|ThunderingHerd|HighestFinalizedBlockNumber|HighestLatestBlockNumber|CacheEmptyBehavior|BatchRequests|SingleRequestErrors|CapacityExceededErrors|TraceExecutionTimeout|Multiplexer|SendRawTransaction))"; \
	  SHARD_HTTPSERVER="^TestHttpServer_"; \
	  SHARD_INTEGRITY="^(TestNetworkRetry_|TestNetworkForward_|TestNetworkIntegrity_|TestHedgeConsensus_|TestEmptyResultAcceptShortCircuit$$|TestNetworkFailsafe_|TestNetworksBootstrap_|TestNetworkAvailability_|TestNetwork_Forward_InfiniteLoopWithAllUpstreamsSkipping$$|TestNetwork_HedgePolicy|TestResultPresence_)"; \
	  SHARD_CONTAINER_CACHE="^TestEvmJsonRpcCache_(DynamoDB|Redis)$$"; \
	  SHARD_CHAOS="^TestChainFeed_ConvergesUnderFaults$$"; \
	  SHARD_CHAIN_TRACKER="^(TestServedTip|TestNetworkIntake_|TestNetworkCacheHead_|TestForward_|TestWebSocket_)"; \
	  SHARD_SVM="^TestSvm_"; \
	  SHARD_VIRTUAL_FILTERS="^TestVirtualFilters_"; \
	  SKIP_ALL="$$SHARD_CONSENSUS|$$SHARD_NETWORK|$$SHARD_HTTPSERVER|$$SHARD_INTEGRITY|$$SHARD_CONTAINER_CACHE|$$SHARD_CHAOS|$$SHARD_CHAIN_TRACKER|$$SHARD_SVM|$$SHARD_VIRTUAL_FILTERS|^TestConsensusPolicy_DSL|^TestHttp_"; \
	  pids=(); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_CONSENSUS" -test.parallel 4 $(call cover_bin,erpc-consensus) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_NETWORK" $(call cover_bin,erpc-network) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_HTTPSERVER" $(call cover_bin,erpc-httpserver) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_INTEGRITY" $(call cover_bin,erpc-integrity) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 15m -test.run "$$SHARD_CONTAINER_CACHE" $(call cover_bin,erpc-container-cache) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_CHAOS" $(call cover_bin,erpc-chaos) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_CHAIN_TRACKER" $(call cover_bin,erpc-chain-tracker) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_SVM" $(call cover_bin,erpc-svm) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.run "$$SHARD_VIRTUAL_FILTERS" $(call cover_bin,erpc-virtual-filters) & pids+=($$!); \
	  /tmp/erpc.test -test.v -test.timeout 10m -test.skip "$$SKIP_ALL" $(call cover_bin,erpc-rest) & pids+=($$!); \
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
