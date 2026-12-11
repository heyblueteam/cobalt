.PHONY: build test integration e2e

build:
	go build -o bin/cobalt ./cmd/cobalt

# -p 1 runs packages serially. Several packages spawn their own rqlited
# docker container per test; running packages in parallel created 30+
# concurrent containers, starved CPU under -race, and caused websocket
# tests in internal/server/api to miss their 5s frame-round-trip deadlines.
# Serial packages add ~2min wall-clock and eliminate the flake class.
test:
	go test -race -p 1 ./...

# The harness owns the machine-wide Swarm for the full deploy package suite.
# It refuses to run if Docker is already in Swarm mode, so this target cannot
# accidentally tear down a developer's cluster.
integration:
	COBALT_RUN_INTEGRATION=1 go test -v -count=1 -p 1 -timeout 35m -tags=integration \
		-run '^(TestCreateGitFixtureIsDeterministic|TestDecodeSSEData|TestChaos_|TestStableRouter_)' \
		./pkg/testutil/integration ./internal/server/deploy

e2e:
	@: $${COBALT_E2E_HOST?set COBALT_E2E_HOST to your cobalt daemon (see e2e/README.md)}
	@: $${COBALT_E2E_API_KEY?set COBALT_E2E_API_KEY to a valid API key}
	go test -v -timeout 30m ./e2e/...
