# The checks of Switchboard (docs/developer-guide.md). `make help` lists the targets.
#
#   make fast             the inner loop: build and short tests, a few seconds
#   make check            every check that a pull request runs, except the two that compare with BASE
#   make release-check    check, then the slow and deep checks of a release

GO       ?= go
TOOL     := $(GO) tool -modfile=tools/go.mod
BASE     ?= origin/main
COVER    := coverage/cover.out
MUTATE   := ./internal/... ./cmd/...
FUZZTIME ?= 5m
STRESS   ?= 30
# The time for each package in make stress. 50 runs of a slow package take more than the 10m default of go test.
STRESS_TIMEOUT ?= 90m
RAPID    ?= 100000
SHELLCHECK ?= shellcheck
E2E      := cd ci/e2e &&

.DEFAULT_GOAL := fast
.PHONY: help fast fmt fmt-check tidy-check lint test floor cover deadcode vuln docs design workflows shell check \
	diff-cover mutation-changed mutation badges e2e-deps e2e lighthouse fuzz stress props nix release-check

help: ## List the targets.
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

fast: ## Inner loop: build, vet and short tests.
	$(GO) build ./...
	$(GO) test -short ./...

fmt: ## Format the code.
	$(TOOL) golangci-lint fmt

fmt-check: ## Fail when the code is not formatted.
	$(TOOL) golangci-lint fmt --diff

tidy-check: ## Fail when go.mod or tools/go.mod is not tidy.
	$(GO) mod tidy -diff
	cd tools && $(GO) mod tidy -diff

lint: ## Lint rules of .golangci.yml.
	$(TOOL) golangci-lint run

test: ## All tests, with the race detector, in random order, with coverage.
	@mkdir -p coverage
	$(GO) test -race -shuffle=on -covermode=atomic -coverpkg=./... -coverprofile=$(COVER) ./...

floor: ## Coverage floor of ci/coverage.json. Run after make test.
	@$(GO) run ./ci/cmd/covercheck floor -profile $(COVER)

cover: test floor ## Tests, then the coverage floor.

deadcode: ## Fail on functions that nothing reaches, tests included.
	@out="$$($(TOOL) deadcode -test ./...)"; if [ -n "$$out" ]; then echo "$$out"; exit 1; fi

vuln: ## Known vulnerabilities in the code paths that run.
	$(TOOL) govulncheck ./...

docs: ## Writing rules of ci/docs-lint.json.
	$(GO) run ./ci/cmd/docslint

design: ## Every board in design/screens.json has its picture.
	$(GO) run ./ci/cmd/designmap

check: fmt-check tidy-check lint cover deadcode vuln docs design workflows shell ## Every pull request check, except the BASE ones.

diff-cover: ## Coverage of the lines changed since BASE. Run after make test.
	@$(GO) run ./ci/cmd/covercheck diff -profile $(COVER) -base $(BASE)

mutation-changed: ## Mutation testing of the lines changed since BASE. Nothing to do when no product Go file changed.
	@if git diff --quiet $(BASE) -- 'internal/*.go' 'cmd/*.go' ':!*_test.go'; then \
		echo "No product Go file changed since $(BASE): no mutants."; \
	else \
		$(TOOL) gremlins unleash --diff $(BASE) $(MUTATE); \
	fi

mutation: ## Mutation testing of all product code. The report is coverage/mutation.json.
	@mkdir -p coverage
	$(TOOL) gremlins unleash -o coverage/mutation.json $(MUTATE)

workflows: ## Lint the GitHub workflows with actionlint. With shellcheck on PATH, it checks their scripts too.
	$(TOOL) actionlint

shell: ## Lint the shell scripts of ci/ with shellcheck.
	$(SHELLCHECK) ci/*.sh

e2e-deps: ## Install the pinned packages of the browser checks, and Chromium for Playwright.
	$(E2E) npm ci && npx playwright install chromium

e2e: ## The browser checks of the portal: Playwright with axe on each page, in light and dark, and the owner's flows.
	$(E2E) npx playwright test

lighthouse: ## Lighthouse on the main portal pages. Set CHROME_PATH to a Chrome or Chromium.
	$(E2E) npx lhci autorun

badges: ## The README badge files from the last test and mutation runs, in coverage/badges.
	@$(GO) run ./ci/cmd/badges coverage/badges -coverage $(COVER) -mutation coverage/mutation.json \
		-lighthouse ci/e2e/reports/lighthouse/manifest.json

fuzz: ## Every fuzz target for FUZZTIME.
	GO="$(GO)" FUZZTIME=$(FUZZTIME) ci/fuzz.sh

stress: ## All tests STRESS times, with the race detector, in random order, to find flaky tests.
	$(GO) test -race -shuffle=on -count=$(STRESS) -timeout=$(STRESS_TIMEOUT) ./...

props: ## Property tests of the packages that use rapid, with RAPID cases each.
	$(GO) test -count=1 $$($(GO) list -f '{{range .TestImports}}{{if eq . "pgregory.net/rapid"}}{{$$.ImportPath}}{{end}}{{end}}' ./...) \
		-args -rapid.checks=$(RAPID)

nix: ## The Nix package and its checks, then a second build that must give the same bytes.
	nix flake check -L
	nix build -L .#switchboard --rebuild

release-check: check e2e mutation lighthouse fuzz stress props nix ## Everything a release runs.
