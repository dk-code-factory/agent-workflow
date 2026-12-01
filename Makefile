.PHONY: build test test-core test-support check dist
build:
	python3 scripts/build-guardians.py
	go build -o bin/agent-workflow ./cmd/agent-workflow
	go build -o bin/agent-workflow-runtime ./cmd/agent-workflow-runtime
test: test-core
	python3 scripts/prfix_race.py --all --shards 4 --cache
# CI runs race shards in separate jobs; local workflows reuse successful Go results.
WORKFLOW_TEST_SHARDS ?= 4
test-core: test-support
	python3 scripts/prfix_race.py --package ./pkg/workflows --all --shards $(WORKFLOW_TEST_SHARDS) --cache
# PR CI distributes the workflow package separately; release/local checks retain it.
test-support: portable-prfix-test
	@packages=$$(go list ./...) || exit $$?; \
	packages=$$(printf '%s\n' "$$packages" | sed '\|/pkg/prfix$$|d; \|/pkg/workflows$$|d') || exit $$?; \
	test -n "$$packages" || { echo 'No supporting Go packages discovered' >&2; exit 1; }; \
	go test -race -timeout 90m $$packages
check: release-tooling-test portable-prfix-test
	go vet ./...
	go run ./cmd/agent-workflow validate workflows/parallel-review.yml
	go run ./cmd/agent-workflow validate workflows/classify.yml
	go run ./cmd/agent-workflow validate workflows/develop.yml
dist:
	python3 scripts/build-release.py --smoke

.PHONY: go-deps go-locks-check release-check release-tooling-test
go-deps:
	go mod tidy
	go mod download all
go-locks-check:
	python3 scripts/go_locks.py
release-check: release-tooling-test
	python3 scripts/validate-release.py "$(TAG)"
release-tooling-test: go-locks-check
	python3 -m unittest discover -s scripts -p 'test_*.py' -v

.PHONY: ui-install ui-check ui-test ui-build ui-browser-test
ui-install:
	npm ci --prefix ui --ignore-scripts
ui-check:
	npm run check --prefix ui
ui-test:
	npm test --prefix ui
ui-build:
	npm run build --prefix ui
ui-browser-test: ui-build
	npm run test:consumers --prefix ui
	npm run test:browser --prefix ui

.PHONY: ui-flows-check ui-pr-check ui-flow-checker-test
BASE ?= origin/main
ui-flows-check:
	node ui/scripts/flows-check.mjs --base="$(BASE)"
ui-flow-checker-test:
	node --test ui/scripts/flows-check.test.mjs
ui-pr-check: ui-flow-checker-test
	node ui/scripts/flows-check.mjs --base="$(BASE)" --run

.PHONY: portable-prfix-test
portable-prfix-test:
	python3 -B -m unittest discover -s examples/pr-fix/tests -p 'test_*.py' -v

# Local fake gateways only. Require the owned source-built artifact so the
# custom Codex arms cannot silently skip and masquerade as cross-provider proof.
.PHONY: managed-conformance
managed-conformance:
	@test -n "$$AGENT_WORKFLOW_TEST_MANAGED_CODEX_MANIFEST" && test -f "$$AGENT_WORKFLOW_TEST_MANAGED_CODEX_MANIFEST" || { echo 'Set AGENT_WORKFLOW_TEST_MANAGED_CODEX_MANIFEST to the prepared source-build manifest' >&2; exit 1; }
	AGENT_WORKFLOW_SDK_TEST=1 go test -race ./pkg/workflows ./pkg/clirunner -run '^TestManagedCodex|^TestManagedConversation|^TestManagedSDK|^TestSDKManaged|^TestSDKBrokerNativeStreamBoundaries$$|^TestManagedPublicAgentTaskNativeContinuation$$|^TestSDKMixedNative|^TestManagedAdmission' -count=1 -v

.PHONY: managed-container-conformance
managed-container-conformance:
	@test -n "$$AGENT_WORKFLOW_TEST_MANAGED_CODEX_MANIFEST" && test -f "$$AGENT_WORKFLOW_TEST_MANAGED_CODEX_MANIFEST" || { echo 'Set AGENT_WORKFLOW_TEST_MANAGED_CODEX_MANIFEST to the current immutable native artifact' >&2; exit 1; }
	@test -n "$$AGENT_WORKFLOW_TEST_MANAGED_CONTAINER_IMAGE" || { echo 'Set AGENT_WORKFLOW_TEST_MANAGED_CONTAINER_IMAGE to the owned pinned deterministic fixture image' >&2; exit 1; }
	@test -n "$$AGENT_WORKFLOW_TEST_MANAGED_ALIASED_IMAGE" && test -n "$$AGENT_WORKFLOW_TEST_MANAGED_WRONG_LABEL_IMAGE" || { echo 'Set the owned aliased-native and wrong-build-label negative image IDs from the fixture receipt' >&2; exit 1; }
	AGENT_WORKFLOW_SDK_TEST=1 go test -race -timeout 120m ./pkg/clirunner -run '^TestManagedConversation|^TestManagedPublicAgentTaskNativeContinuation$$|^TestManagedCodexProductionEngine|^TestManagedCodexFreshRepair|^TestManagedSDKFreshRepair|^TestManagedCodex(OriginalMessage|CancelledBatch|ForeignRawCall|Terminal|Unknown|KnownDenial)|^TestManagedCodexContainer|^TestSDKManagedProductionEngine|^TestSDKManagedTerminal|^TestSDKManagedKnownTerminal' -count=1 -v
