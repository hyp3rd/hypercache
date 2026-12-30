include .project-settings.env

GOLANGCI_LINT_VERSION ?= v2.16.0
BUF_VERSION ?= v1.76.0
GO_VERSION ?= 1.27.5
GCI_PREFIX ?= github.com/hyp3rd/hypercache
PROTO_ENABLED ?= true

GOFILES = $(shell find . -type f -name '*.go' -not -path "./pkg/api/*" -not -path "./vendor/*" -not -path "./.gocache/*" -not -path "./.git/*" -not -path "./.claude/*")

init:
	@if [ -x ./setup-project.sh ]; then \
		./setup-project.sh --module $(shell grep "^module " go.mod | awk '{print $$2}'); \
	fi
	$(MAKE) prepare-toolchain
	@if [ "$(PROTO_ENABLED)" = "true" ]; then $(MAKE) prepare-proto-tools; fi

test:
	RUN_INTEGRATION_TEST=yes go test -tags test -v -timeout 5m -cover ./...

test-race:
	RUN_INTEGRATION_TEST=yes go test -tags test -race -count=10 -shuffle=on -timeout=15m ./...

typecheck:
	@echo "Running go vet..."
	go vet -tags test ./...

build:
	@echo "Building..."
	go build -v ./...

# examples checks the programs under __examples. The ./... patterns of the
# other targets skip that directory, because its name starts with an
# underscore, so nothing else notices when a change to the API breaks one.
# An example is what a user copies: it may use the module's public API
# only, and it builds, vets and lints like the rest of the code.
EXAMPLES = $(patsubst %/,./%,$(sort $(dir $(wildcard __examples/*/*.go))))

examples:
	@echo "Checking the examples ($(words $(EXAMPLES)) programs)..."
	@if grep -rn '"$(GCI_PREFIX)/internal/' __examples/; then \
		echo "an example imports an internal package: code outside the module cannot do that"; \
		exit 1; \
	fi
	go build $(EXAMPLES)
	go vet $(EXAMPLES)
	staticcheck $(EXAMPLES)
	golangci-lint run $(EXAMPLES)

start-dev-cluster: stop-dev-cluster
	@echo "building and lifting a new hypercache stack"
	@echo
	COMPOSE_BAKE=true docker compose -f docker-compose.cluster.yml up --build

stop-dev-cluster:
	@echo "Stopping any previously running stack"
	@echo
	docker compose -f docker-compose.cluster.yml down -v --rmi local --remove-orphans

# OIDC end-to-end example. The full stack — cache cluster +
# Keycloak + Monitor — is defined and orchestrated from the
# monitor repo's `examples/oidc/`. This target is a thin
# passthrough so cache-repo operators can boot the stack
# without leaving their working tree. The monitor repo must be
# cloned as a sibling: ../hypercache-monitor.
start-oidc:
	@if [ ! -f ../hypercache-monitor/examples/oidc/docker-compose.yml ]; then \
		echo "expected ../hypercache-monitor/examples/oidc/docker-compose.yml; clone the monitor repo as a sibling"; \
		exit 1; \
	fi
	$(MAKE) -C ../hypercache-monitor start-oidc

stop-oidc:
	@if [ ! -f ../hypercache-monitor/examples/oidc/docker-compose.yml ]; then exit 0; fi
	$(MAKE) -C ../hypercache-monitor stop-oidc

clean-oidc:
	@if [ ! -f ../hypercache-monitor/examples/oidc/docker-compose.yml ]; then exit 0; fi
	$(MAKE) -C ../hypercache-monitor clean-oidc

# test-cluster brings up the 5-node docker-compose cluster, waits for
# every node's /healthz to be 200, runs the cross-node smoke test
# (PUT/GET/DELETE asserted on every node), and tears the stack down —
# always, even on assertion failure — so a failing run leaves no
# stragglers. The shell-script's exit code is propagated so CI can
# fail the build on any regression of the bugs that escaped Phase D
# initial review (factory dropped options, seeds without IDs,
# json.RawMessage on non-owner GET). The resilience phase stops and
# restarts one node; the last phase decommissions one for good.
test-cluster: stop-dev-cluster
	@echo "spinning up cluster + running cross-node smoke + resilience + decommission"
	@echo
	docker compose -f docker-compose.cluster.yml up --build -d
	@bash scripts/tests/wait-for-cluster.sh
	@rc=0; bash scripts/tests/10-test-cluster-api.sh || rc=$$?; \
		if [ $$rc -eq 0 ]; then \
			echo ""; echo "smoke ok — running resilience phase"; echo ""; \
			bash scripts/tests/20-test-cluster-resilience.sh || rc=$$?; \
		fi; \
		if [ $$rc -eq 0 ]; then \
			echo ""; echo "resilience ok — running decommission phase"; echo ""; \
			bash scripts/tests/40-test-cluster-decommission.sh || rc=$$?; \
		fi; \
		echo ""; echo "tearing down cluster (rc=$$rc)"; \
		docker compose -f docker-compose.cluster.yml down -v --rmi local --remove-orphans >/dev/null 2>&1 || true; \
		exit $$rc

# ci aggregates the gates required before declaring a task done (see AGENTS.md).
ci: lint typecheck test-race pre-commit sec build examples
	@echo "All CI gates passed."

# bench runs every benchmark in the module and no tests. BENCH narrows the
# selection (a -bench regexp), BENCHTIME changes how long each one runs:
#   make bench BENCH='DistGet' BENCHTIME=3s
BENCH ?= .
BENCHTIME ?= 1s

bench:
	go test -tags test -run '^$$' -bench='$(BENCH)' -benchmem -benchtime=$(BENCHTIME) -timeout 30m ./...

# bench-baseline records five runs of every benchmark in bench-baseline.txt,
# the input benchstat compares a later run against.
bench-baseline:
	go test -tags test -run '^$$' -bench='$(BENCH)' -benchmem -benchtime=$(BENCHTIME) -count=5 -timeout 60m ./... | tee bench-baseline.txt

# bench-compare measures the working tree against another checkout of this
# module on this machine, and fails when the working tree is slower or
# allocates more past the limits scripts/ci/bench-compare.sh documents. It
# is what the bench workflow runs on a pull request, with the base of the
# pull request as the other checkout, and takes about twenty minutes. A
# loss made on purpose is named in scripts/ci/bench-accepted.txt. It needs
# benchstat:
#   go install golang.org/x/perf/cmd/benchstat@latest
#   git worktree add ../hypercache-base origin/main
#   make bench-compare BASE=../hypercache-base
BASE ?=

bench-compare:
	@if [ -z "$(BASE)" ]; then echo "usage: make bench-compare BASE=<path to the other checkout>"; exit 2; fi
	bash scripts/ci/bench-compare.sh "$(BASE)" . bench-compare

# cover runs every test once and writes coverage.out, with coverage counted
# across packages: a line of pkg/backend that only a test under tests/
# reaches counts as covered. The helper packages under tests/ are not part
# of what is measured. It fails when the module's coverage is below
# COVERAGE_MIN percent, the floor .project-settings.env sets for this
# target and for the coverage job of the test workflow alike:
#   make cover COVERAGE_MIN=95    (another floor for one run)
#   make cover COVERAGE_MIN=      (no floor)
COVERPKGS = $(shell go list ./... | grep -v '/tests' | paste -sd, -)

cover:
	RUN_INTEGRATION_TEST=yes go test -tags test -count=1 -timeout=15m -covermode=atomic -coverpkg='$(COVERPKGS)' -coverprofile=coverage.out ./...
	@COVERAGE_MIN='$(COVERAGE_MIN)' bash scripts/ci/coverage-summary.sh coverage.out

# run-example runs the example specified in the example variable with the optional arguments specified in the ARGS variable.
run-example:
	go run ./__examples/$(group)/*.go $(ARGS)

update-deps:
	go get -u -t ./... && go mod tidy -v && go mod verify

# check_command_exists expands to a recipe line that succeeds if the
# given command resolves on PATH, otherwise prints "<cmd> command not
# found" and exits non-zero. Used by prepare-base-tools' chain of
# `$(call check_command_exists,X) || install-fallback` lines: the
# first failure message above is the developer-facing hint; the
# install fallback fires when the tool itself is genuinely missing.
define check_command_exists
@which $(1) > /dev/null 2>&1 || (echo "$(1) command not found" && exit 1)
endef

prepare-toolchain: prepare-base-tools

prepare-base-tools:
	$(call check_command_exists,docker) || (echo "Docker is missing, install it before starting to code." && exit 1)

	$(call check_command_exists,git) || (echo "git is not present on the system, install it before starting to code." && exit 1)

	$(call check_command_exists,go) || (echo "golang is not present on the system, download and install it at https://go.dev/dl" && exit 1)

	@echo "Installing gci...\n"
	$(call check_command_exists,gci) || go install github.com/daixiang0/gci@latest

	@echo "Installing gofumpt...\n"
	$(call check_command_exists,gofumpt) || go install mvdan.cc/gofumpt@latest

	@echo "Installing golangci-lint $(GOLANGCI_LINT_VERSION)...\n"
	$(call check_command_exists,golangci-lint) || curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh | sh -s -- -b "$$(go env GOPATH)/bin" $(GOLANGCI_LINT_VERSION)

	@echo "Installing staticcheck...\n"
	$(call check_command_exists,staticcheck) || go install honnef.co/go/tools/cmd/staticcheck@latest

	@echo "Installing govulncheck...\n"
	$(call check_command_exists,govulncheck) || go install golang.org/x/vuln/cmd/govulncheck@latest

	@echo "Installing gosec...\n"
	$(call check_command_exists,gosec) || go install github.com/securego/gosec/v2/cmd/gosec@latest

	@echo "Checking if pre-commit is installed..."
	pre-commit --version >/dev/null 2>&1 || echo "pre-commit not found; skipping hook installation (optional)"
	@if command -v pre-commit >/dev/null 2>&1; then \
		echo "Initializing pre-commit..."; \
		pre-commit validate-config || pre-commit install && pre-commit install-hooks; \
		echo "Installing pre-commit hooks..."; \
		pre-commit install; \
		pre-commit install-hooks; \
	fi

update-toolchain:
	@echo "Updating buf to latest..."
	go install github.com/bufbuild/buf/cmd/buf@latest && echo "buf version: " && buf --version

	@echo "Updating protoc-gen-go..."
	go install google.golang.org/protobuf/cmd/protoc-gen-go@latest

	@echo "Updating protoc-gen-go-grpc..."
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest

	@echo "Updating protoc-gen-openapi..."
	go install github.com/google/gnostic/cmd/protoc-gen-openapi@latest

	@echo "Updating gci...\n"
	go install github.com/daixiang0/gci@latest

	@echo "Updating gofumpt...\n"
	go install mvdan.cc/gofumpt@latest

	@echo "Updating govulncheck...\n"
	go install golang.org/x/vuln/cmd/govulncheck@latest

	@echo "Updating gosec...\n"
	go install github.com/securego/gosec/v2/cmd/gosec@latest

	@echo "Updating staticcheck...\n"
	go install honnef.co/go/tools/cmd/staticcheck@latest


lint: prepare-toolchain
	@echo "Proto lint/format (if enabled and buf is installed)..."
	@if [ "$(PROTO_ENABLED)" = "true" ] && command -v buf >/dev/null 2>&1; then \
		buf lint; \
		buf format -w; \
	elif [ "$(PROTO_ENABLED)" = "true" ]; then \
		echo "buf not installed, skipping proto lint/format (run make prepare-proto-tools to enable)"; \
	else \
		echo "PROTO_ENABLED is not true; skipping proto lint/format"; \
	fi

	@echo "Running gci..."
	@for file in ${GOFILES}; do \
		gci write -s standard -s default -s blank -s dot -s "prefix($(GCI_PREFIX))" -s localmodule --skip-vendor --skip-generated $$file; \
	done

	@echo "\nRunning gofumpt..."
	gofumpt -l -w ${GOFILES}

	@echo "\nRunning staticcheck..."
	staticcheck -tags test ./...

	@echo "\nRunning golangci-lint $(GOLANGCI_LINT_VERSION)..."
	golangci-lint run -v --fix ./...

vet:
	@echo "Running go vet..."

	$(call check_command_exists,shadow) || go install golang.org/x/tools/go/analysis/passes/shadow/cmd/shadow@latest

	go vet -tags test -vettool=$$(which shadow) ./...

sec:
	@echo "Running govulncheck..."
	govulncheck ./...

	@echo "\nRunning gosec..."
	gosec -exclude-generated -exclude-dir=__examples/size -exclude-dir=.claude ./...

docs-build:
	PYENV_VERSION=mkdocs mkdocs build --strict

docs-publish: docs-build
	PYENV_VERSION=mkdocs mkdocs gh-deploy

docs-serve: docs-build
	PYENV_VERSION=mkdocs mkdocs serve

# pre-commit runs the repository hooks over every tracked file. It uses the
# pyenv environment named "pre-commit" when there is one, and fails when
# pre-commit cannot be found: a gate that cannot run has not passed.
pre-commit:
	@if command -v pyenv >/dev/null 2>&1; then \
		eval "$$(pyenv init -)" && pyenv activate pre-commit 2>/dev/null || true; \
	fi; \
	if ! command -v pre-commit >/dev/null 2>&1; then \
		echo "pre-commit command not found"; \
		exit 1; \
	fi; \
	pre-commit run -a trailing-whitespace && \
	pre-commit run -a end-of-file-fixer && \
	pre-commit run -a markdownlint && \
	pre-commit run -a yamllint && \
	pre-commit run -a cspell

# help prints a list of available targets and their descriptions.
help:
	@echo "Available targets:"
	@echo
	@echo "Development commands:"
	@echo "  prepare-toolchain\t\tInstall required development tools (core tooling)"
	@echo "  update-toolchain\t\tUpdate all development tools to their latest versions"
	@echo
	@echo "Testing commands:"
	@echo "  test\t\t\t\tRun all tests in the project"
	@echo "  test-race\t\t\tRun tests with -race -count=10 -shuffle=on"
	@echo "  bench\t\t\t\tRun every benchmark (BENCH=<regexp> BENCHTIME=<duration> to narrow)"
	@echo "  bench-baseline\t\tRecord five runs of every benchmark in bench-baseline.txt"
	@echo "  bench-compare\t\t\tCompare benchmarks with another checkout (BASE=<path>) and fail on a regression"
	@echo "  cover\t\t\t\tRun the tests once with coverage counted across packages (coverage.out)"
	@echo
	@echo "Code quality commands:"
	@echo "  ci\t\t\t\tRun the full quality gate (lint typecheck test-race sec build)"
	@echo "  lint\t\t\t\tRun all linters (gci, gofumpt, staticcheck, golangci-lint)"
	@echo "  typecheck\t\t\tRun go vet"
	@echo "  build\t\t\t\tRun go build ./..."
	@echo "  vet\t\t\t\tRun go vet and shadow analysis"
	@echo "  sec\t\t\t\tRun security analysis (govulncheck, gosec)"
	@echo
	@echo "  update-deps\t\t\tUpdate all dependencies and tidy go.mod"
	@echo
	@echo
	@echo "Documentation commands:"
	@echo "  docs-build"
	@echo "  docs-publish"
	@echo "  docs-serve"
	@echo
	@echo "For more information, see the project README."

.PHONY: init prepare-toolchain prepare-base-tools update-toolchain test test-race typecheck build examples ci bench bench-baseline bench-compare cover vet update-deps lint sec help \
	start-dev-cluster stop-dev-cluster start-oidc stop-oidc clean-oidc
