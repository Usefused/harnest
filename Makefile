PYTHON ?= $(shell command -v python3.14 2>/dev/null || command -v python3.13 2>/dev/null || command -v python3)
GOCACHE ?= $(CURDIR)/.cache/go-build

.PHONY: build test test-go test-sdk test-studio test-playground test-contracts test-parity quality complexity format-check vet schemas skill-quality codebase-map

build:
	GOCACHE=$(GOCACHE) go build -o bin/harnest ./cmd/harnest

test: schemas test-go test-sdk test-studio test-playground

# Build the CLI before running Go tests so contracts/wire has a binary to exercise.
test-go: build
	HARNEST_CONTRACT_CLI=$(CURDIR)/bin/harnest GOCACHE=$(GOCACHE) go test ./...

test-sdk: build
	cd sdk/go && GOCACHE=$(GOCACHE) go test ./...
	cd sdk/node && node --test test/*.test.js
	# Exercise this checkout's unit and runtime SDKs even when another harnest is installed.
	PYTHONPATH="$(CURDIR)/sdk/python" $(PYTHON) -m unittest discover -s sdk/python/unit/tests -p 'test_*.py'
	HARNEST_BINARY=$(CURDIR)/bin/harnest PYTHONPATH="$(CURDIR)/sdk/python" $(PYTHON) -m unittest discover -s sdk/python/tests -p 'test_*.py'

test-studio:
	node --test studio/tests/*.test.mjs

test-playground:
	node tests/javascript/playground_markdown.cjs
	node tests/javascript/playground_workspaces.cjs

# Require real SDK compilers and embedded hosts on the release path.
test-parity: build schemas parity-matrix
	HARNEST_REQUIRE_PARITY=1 HARNEST_CONTRACT_CLI=$(CURDIR)/bin/harnest GOCACHE=$(GOCACHE) go test -count=1 -run '^TestSDKParity' ./cmd/harnest ./cmd/harnest-agent/goappbridge ./internal/agentir ./internal/goruntime ./internal/goruntime/evals ./internal/sidecar ./internal/studio ./schemas
	GOCACHE=$(GOCACHE) go test -tags=harnest_slim -count=1 -run '^TestSDKParityUnitHierarchy$$' ./internal/goruntime

.PHONY: parity-matrix
parity-matrix:
	$(PYTHON) scripts/check_feature_parity.py

test-contracts: build
	HARNEST_CONTRACT_CLI=$(CURDIR)/bin/harnest GOCACHE=$(GOCACHE) go test -count=1 ./contracts/wire

quality: parity-matrix test complexity format-check vet skill-quality codebase-map

complexity:
	GOCACHE=$(GOCACHE) go tool gocyclo -over 10 cmd embedded engine internal schemas

format-check:
	@test -z "$$(gofmt -l cmd embedded engine internal schemas contracts)" || (gofmt -l cmd embedded engine internal schemas contracts; exit 1)

vet:
	GOCACHE=$(GOCACHE) go vet ./...

codebase-map:
	$(PYTHON) scripts/codebase_map.py --check

skill-quality:
	$(PYTHON) scripts/check_skill_quality.py --max-words 400 .

schemas:
	$(PYTHON) scripts/sdk_contract.py --check
	$(PYTHON) -m json.tool schemas/agent-ir.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/compile.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/config.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/project-lock.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/agent-card.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/deployment-plan.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/server.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/extension.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/eval-run-result.schema.json >/dev/null
	$(PYTHON) -m json.tool schemas/eval-runner-summary.schema.json >/dev/null
