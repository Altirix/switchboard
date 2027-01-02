# The checks of Switchboard (docs/developer-guide.md). `make help` lists the targets.
#
#   make fast             the inner loop: build and short tests, a few seconds
#   make fast-changed     the dev tier of CI: build, and short tests of the packages changed since BASE
#   make check            the Go, docs, workflow and shell checks of a pull request, except diff-cover, which needs BASE
#   make release-check    check, then the slow and deep checks of a release

GO       ?= go
TOOL     := $(GO) tool -modfile=tools/go.mod
BASE     ?= origin/main
COVER    := coverage/cover.out
MUTATE   := ./internal/... ./cmd/...
# MUTATE_SKIP are the test support packages that .gremlins.yaml's exclude-files lists. gremlins matches that list
# against paths in the module, so it misses them when it is given packages: mutation-changed leaves them out here.
MUTATE_SKIP := \./internal/(testmcp|mcptest|testcmd|runnertest|gittest|gateway/gatewaytest|remote/remotetest)
FUZZTIME ?= 5m
# One fuzz target, as "package target", for make fuzz. Empty means every target.
FUZZ_TARGET ?=
STRESS   ?= 30
# The packages of make stress. make stress-changed sets them to the packages changed since BASE.
STRESS_PKGS ?= ./...
# The shard of make mutation-shard, from ci/mutation-shards.json.
SHARD    ?=
# The time for each package in make stress. 50 runs of a slow package take more than the 10m default of go test.
STRESS_TIMEOUT ?= 90m
RAPID    ?= 100000
# Runs of each benchmark. ci/bench.json compares the medians.
BENCH_COUNT ?= 6
BENCH    := -run='^$$' -bench=. -benchmem -count=$(BENCH_COUNT) ./...
# The worktree of BASE for make bench-compare. It is a separate module, so ./... of this tree does not hold it.
BENCH_BASE := coverage/bench-base
# The time of make load. Empty means the duration of ci/load.json.
LOADTIME ?=
SHELLCHECK ?= shellcheck
E2E      := cd ci/e2e &&
# The arguments of make design-review, such as ARGS="-screens hosts,sessions -no-before".
ARGS     ?=
# Set to --offline to skip the zizmor audits that ask GitHub, such as impostor commits and known bad actions.
ZIZMOR_FLAGS ?=
# The agentgateway release of make extauthz, and the SHA-256 of its linux-amd64 binary.
AGENTGATEWAY_VERSION ?= 1.8.1
AGENTGATEWAY_SHA256  ?= 69ed119d794b772eaeab84e7384043a8557c3b336c7a1988284ad682549bb191
NIX_FILES := flake.nix $(wildcard nix/*.nix nix/*/*.nix)

.DEFAULT_GOAL := fast
.PHONY: help fast fmt fmt-check tidy-check lint nolint test floor cover deadcode vuln docs design workflows shell txcheck check \
	fast-changed nix-check diff-cover mutation-changed mutation-plan mutation-changed-shard mutation-changed-merge mutation mutation-shard mutation-merge bench bench-compare load badges screenshots design-review e2e-deps e2e-types e2e lighthouse fuzz fuzz-changed stress stress-changed props nix \
	audit nix-lint audit-workflows secrets osv release-check extauthz

help: ## List the targets.
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

fast: ## Inner loop: build, vet and short tests.
	$(GO) build ./...
	$(GO) test -short ./...

fast-changed: ## Build, then short tests of the packages changed since BASE only. The dev tier of CI runs it.
	$(GO) build ./...
	@pkgs="$$(ci/changed-packages.sh $(BASE))"; \
	if [ -z "$$pkgs" ]; then echo "No Go file changed since $(BASE): no tests."; else $(GO) test -short $$pkgs; fi

fmt: ## Format the code.
	$(TOOL) golangci-lint fmt

fmt-check: ## Fail when the code is not formatted.
	$(TOOL) golangci-lint fmt --diff

tidy-check: ## Fail when go.mod or tools/go.mod is not tidy.
	$(GO) mod tidy -diff
	cd tools && $(GO) mod tidy -diff

lint: ## Lint rules of .golangci.yml.
	$(TOOL) golangci-lint run

nolint: ## Fail when the count of lint suppressions is not the maximum of ci/nolint.json. It may only go down.
	$(GO) run ./ci/cmd/nolintcheck

test: ## All tests, with the race detector, in random order, with coverage.
	@mkdir -p coverage
	$(GO) test -race -shuffle=on -covermode=atomic -coverpkg=./... -coverprofile=$(COVER) ./...

floor: ## Coverage floor of ci/coverage.json. Run after make test.
	@$(GO) run ./ci/cmd/covercheck floor -profile $(COVER)

cover: test floor ## Tests, then the coverage floor.

deadcode: ## Fail on functions that nothing reaches, tests included.
	@out="$$($(TOOL) deadcode -test ./...)"; if [ -n "$$out" ]; then echo "$$out"; exit 1; fi

txcheck: ## Fail when a transaction of the state store starts a process, a request or a second transaction.
	$(GO) run ./ci/cmd/txcheck

vuln: ## Known vulnerabilities in the code paths that run.
	$(TOOL) govulncheck ./...

docs: ## Writing rules of ci/docs-lint.json.
	$(GO) run ./ci/cmd/docslint

design: ## Each board of design/screens.json has its picture, and the portal's colours have a dark value and enough contrast.
	$(GO) run ./ci/cmd/designmap
	$(GO) run ./ci/cmd/contrast

design-review: ## Review sheets of the design screens in design-review/: Before, After and Board (design/README.md).
	$(GO) run ./ci/cmd/designreview $(ARGS)

check: fmt-check tidy-check lint nolint txcheck cover deadcode vuln docs design workflows shell ## The Go, docs, workflow and shell checks of a pull request, except diff-cover.

diff-cover: ## Coverage of the lines changed since BASE. Run after make test.
	@$(GO) run ./ci/cmd/covercheck diff -profile $(COVER) -base $(BASE)

# mutation-changed gathers coverage of the changed packages only. A mutant runs the tests of its own package, so the
# others add time and no verdict.
mutation-changed: ## Mutation testing of the lines changed since BASE. Nothing to do when no product Go file changed.
	@if git diff --quiet $(BASE) -- 'internal/*.go' 'cmd/*.go' ':!*_test.go'; then \
		echo "No product Go file changed since $(BASE): no mutants."; \
	else \
		$(TOOL) gremlins unleash --diff $(BASE) $$(ci/changed-packages.sh $(BASE) internal cmd | tr ' ' '\n' | grep -v -x -E '$(MUTATE_SKIP)'); \
	fi

# The product Go files changed since BASE, as ./paths, less the test support packages of MUTATE_SKIP.
CHANGED_PRODUCT = git diff --name-only --diff-filter=d $(BASE) -- 'internal/*.go' 'cmd/*.go' ':!*_test.go' | \
	sed 's|^|./|' | grep -v -E '^$(MUTATE_SKIP)/[^/]+$$'

mutation-plan: ## The shards of ci/mutation-shards.json that hold a product Go file changed since BASE, as a JSON list.
	@$(GO) run ./ci/cmd/mutation plan $$($(CHANGED_PRODUCT))

mutation-changed-shard: ## make mutation-changed for one SHARD of make mutation-plan. Run mutation-changed-merge after.
	@mkdir -p coverage
	@test -n "$(SHARD)" || { echo "Set SHARD to a name that make mutation-plan gives." >&2; exit 2; }
	args="$$($(GO) run ./ci/cmd/mutation shard $(SHARD) \
		$$(ci/changed-packages.sh $(BASE) internal cmd | tr ' ' '\n' | grep -v -x -E '$(MUTATE_SKIP)'))" && \
		$(TOOL) gremlins unleash --diff $(BASE) --threshold-efficacy 0 --threshold-mcover 0 \
		-o coverage/mutation-$(SHARD).json $$args

mutation-changed-merge: ## Sum the reports of make mutation-changed-shard in coverage/, against .gremlins.yaml.
	@$(GO) run ./ci/cmd/mutation merge -partial -o coverage/mutation.json coverage

bench: ## Benchmarks of this tree. The output is coverage/bench.txt.
	@mkdir -p coverage
	$(GO) test $(BENCH) > coverage/bench.txt; status=$$?; cat coverage/bench.txt; exit $$status

bench-compare: ## Benchmarks of BASE and of this tree, then the limits of ci/bench.json.
	@mkdir -p coverage
	-@git worktree remove --force $(BENCH_BASE) 2>/dev/null
	git worktree add --detach $(BENCH_BASE) $(BASE)
	cd $(BENCH_BASE) && $(GO) test $(BENCH) > ../bench-base.txt; status=$$?; \
		cd - >/dev/null && git worktree remove --force $(BENCH_BASE) && exit $$status
	$(GO) test $(BENCH) > coverage/bench.txt
	$(TOOL) benchstat coverage/bench-base.txt coverage/bench.txt > coverage/benchstat.txt
	@$(GO) run ./ci/cmd/benchcheck coverage/bench-base.txt coverage/bench.txt > coverage/benchcheck.md; status=$$?; \
		cat coverage/benchcheck.md; exit $$status

load: ## Load and soak run of ci/load.json, with the race detector. The report is coverage/load.md.
	@mkdir -p coverage
	$(GO) run -race ./ci/cmd/loadtest $(if $(LOADTIME),-duration $(LOADTIME)) -report coverage/load.md

mutation: ## Mutation testing of all product code. The report is coverage/mutation.json.
	@mkdir -p coverage
	$(TOOL) gremlins unleash -o coverage/mutation.json $(MUTATE)

mutation-shard: ## Mutation testing of one SHARD of ci/mutation-shards.json. The release runs the shards at once.
	@mkdir -p coverage
	@test -n "$(SHARD)" || { echo "Set SHARD to a name of ci/mutation-shards.json." >&2; exit 2; }
	args="$$($(GO) run ./ci/cmd/mutation shard $(SHARD) $(MUTATE))" && \
		$(TOOL) gremlins unleash --threshold-efficacy 0 --threshold-mcover 0 -o coverage/mutation-$(SHARD).json $$args

mutation-merge: ## Sum the shard reports in coverage/ into coverage/mutation.json, against the thresholds of .gremlins.yaml.
	@$(GO) run ./ci/cmd/mutation merge -o coverage/mutation.json coverage

workflows: ## Lint the GitHub workflows with actionlint. With shellcheck on PATH, it checks their scripts too.
	$(TOOL) actionlint

shell: ## Lint the shell scripts of ci/ with shellcheck.
	$(SHELLCHECK) ci/*.sh

e2e-deps: ## Install the pinned packages of the browser checks, and Chromium for Playwright.
	$(E2E) npm ci && npx playwright install chromium

e2e-types: ## Type checks of the browser check code, with the rules of ci/e2e/tsconfig.json.
	$(E2E) npx tsc -p .

e2e: ## The browser checks of the portal: Playwright with axe on each page, in light and dark, and the owner's flows.
	$(E2E) npx playwright test

screenshots: ## The portal screenshots of ci/e2e/screenshots.json, in docs/screenshots. Run after a change to a page.
	$(E2E) npx playwright test --config screenshots.config.ts

lighthouse: ## Lighthouse on the main portal pages. Set CHROME_PATH to a Chrome or Chromium.
	$(E2E) npx lhci autorun

badges: ## The README badge files from the last test and mutation runs, in coverage/badges.
	@$(GO) run ./ci/cmd/badges coverage/badges -coverage $(COVER) -mutation coverage/mutation.json \
		-lighthouse ci/e2e/reports/lighthouse/manifest.json

extauthz: ## The hub's scope check behind nginx (NGINX, or nginx on the PATH) and the pinned agentgateway (docs/gateway.md, section 10.4).
	GO="$(GO)" AGENTGATEWAY_VERSION=$(AGENTGATEWAY_VERSION) AGENTGATEWAY_SHA256=$(AGENTGATEWAY_SHA256) ci/extauthz.sh

fuzz: ## Every fuzz target, or FUZZ_TARGET only, for FUZZTIME.
	GO="$(GO)" FUZZTIME=$(FUZZTIME) FUZZ_TARGET="$(FUZZ_TARGET)" ci/fuzz.sh

fuzz-changed: ## make fuzz of the targets in the packages changed since BASE. Nothing to do when none has a target.
	@pkgs="$$(ci/changed-packages.sh $(BASE))"; \
	if [ -z "$$pkgs" ] || ! $(GO) test -list '^Fuzz' $$pkgs | grep -q '^Fuzz'; then \
		echo "No fuzz target in a package changed since $(BASE): nothing to fuzz."; \
	else GO="$(GO)" FUZZTIME=$(FUZZTIME) FUZZ_PKGS="$$pkgs" ci/fuzz.sh; fi

stress: ## The tests of STRESS_PKGS STRESS times, with the race detector, in random order, to find flaky tests.
	$(GO) test -race -shuffle=on -count=$(STRESS) -timeout=$(STRESS_TIMEOUT) $(STRESS_PKGS)

stress-changed: ## make stress of the packages changed since BASE. Nothing to do when no Go file changed.
	@pkgs="$$(ci/changed-packages.sh $(BASE))"; \
	if [ -z "$$pkgs" ]; then echo "No Go file changed since $(BASE): nothing to stress."; \
	else $(MAKE) --no-print-directory stress STRESS_PKGS="$$pkgs"; fi

props: ## Property tests of the packages that use rapid, with RAPID cases each.
	$(GO) test -count=1 $$($(GO) list -f '{{range .TestImports}}{{if eq . "pgregory.net/rapid"}}{{$$.ImportPath}}{{end}}{{end}}' ./...) \
		-args -rapid.checks=$(RAPID)

nix-check: ## The Nix package and its checks, with the VM tests of the NixOS module. The pull request tier runs it.
	nix flake check -L

nix: nix-check ## make nix-check, then a second build that must give the same bytes. The release tier runs it.
	nix build -L .#switchboard --rebuild

# The audit tools come from the flake: nix develop .#audit --command make audit
audit: nix-lint audit-workflows secrets osv ## Every audit of the project: Nix lint, workflow security, secrets, dependencies.

nix-lint: ## Lint and format checks of the Nix files: statix, deadnix and nixfmt.
	statix check .
	deadnix --fail $(NIX_FILES)
	nixfmt --check $(NIX_FILES)

audit-workflows: ## Security lint of the workflows and dependabot.yml with zizmor, rules in .github/zizmor.yml.
	zizmor $(ZIZMOR_FLAGS) --config .github/zizmor.yml .github

secrets: ## Secrets in every commit of the history and in the files of this tree, with gitleaks.
	gitleaks git --no-banner --redact .
	gitleaks dir --no-banner --redact .

osv: ## Known vulnerabilities of the Go, tools and npm dependencies and the pinned actions, from osv.dev.
	osv-scanner scan source -r .

release-check: check e2e-types audit e2e extauthz mutation lighthouse fuzz stress props load bench-compare nix ## Everything a release runs, except CodeQL.
