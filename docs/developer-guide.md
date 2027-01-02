# Developer guide

This guide tells you how to build, test and release Switchboard. It names each check, how to run it, and when it fails.

## 1. Set up

You need Go and make. The `go.mod` file names the Go version. Go downloads that version when your Go is older.

| Way | Command |
|---|---|
| Go from your system | `make fast` |
| Go from Nix | `nix develop`, then `make fast` |

The other tools are pinned in `tools/go.mod`: golangci-lint, gremlins, deadcode and govulncheck. Make runs them with `go tool`. The first run builds them, so it is slow. Later runs use the Go build cache.

## 2. Repository layout

| Path | Content |
|---|---|
| `cmd/switchboard` | The one binary |
| `internal/` | The product code. `gateway` is the MCP front end, `child` the stdio bridge, `jsonrpc` the messages, `gate` the push gate rules. |
| `internal/testmcp` | A fake MCP server for tests. A test binary runs it as a child when `SWITCHBOARD_TEST_MCP` is set. |
| `ci/` | The check programs that CI runs, with their configs and tests |
| `tools/go.mod` | The pinned versions of the check tools |
| `nix/` | The Nix package, the NixOS module, its VM test and its build-time config check |
| `docs/` | Design records and this guide |
| `design/` | The design map of the portal: each screen with its boards and what they show, the board pictures, and the review sheet settings ([design/README.md](../design/README.md)) |

## 3. The two loops

Use the fast loop while you work. CI runs the full check on each pull request. The release runs the deep checks.

| Loop | Command | Time | What it runs |
|---|---|---|---|
| Fast | `make fast` | Seconds | Build, vet, tests in short mode |
| Dev tier of CI | `make fast-changed BASE=origin/main` | Seconds | Build, then the short tests of the changed packages only |
| Pull request | `make check` | A few minutes | Format, lint, the lint suppression count, all tests with the race detector, coverage, dead code, vulnerabilities, docs, design map |
| Pull request, compared with the base | `make diff-cover BASE=origin/main` | Seconds | Coverage of the changed lines |
| Before a large change merges | `make mutation-changed bench-compare nix BASE=origin/main` | Minutes | Mutation testing of the changed lines, the benchmark gate and the Nix checks. The pr tier of CI runs the first and the last. |
| Audits | `nix develop .#audit --command make audit` | A minute | Nix lint, workflow security, secrets, known vulnerabilities of every dependency |
| Release | `make release-check` | Hours | All of the above, then full mutation testing, benchmarks, fuzzing, stress runs, deep property tests and the Nix build |

`make help` lists every target. Each CI step runs one target, so you can run a failed step on your machine.

A slow test can return early when `testing.Short()` is true. The fast loop then stays fast, and the full check runs it all.

## 4. Lint rules

`.golangci.yml` holds the rules. Run `make lint`, and `make fmt` to format.

| Rule | Limit |
|---|---|
| `gocognit` | Cognitive complexity of 20 a function |
| `funlen` | 120 lines a function, without comments |
| `nestif` | Nested `if` complexity of 5 |
| `exhaustive` | A `switch` on an enum names each value, or has a `default` |
| `errorlint`, `errcheck`, `nilerr` | Every error is checked and wrapped with `%w` |
| `gosec` | No known insecure pattern. A `nolint` comment must give the reason. |
| `depguard` | Pure packages import no I/O, clock, randomness or network |
| `forbidigo` | No `t.Skip` and no `time.Sleep`. No unbounded read, implicit child environment, raw connection or new proxy. The runner changes files through an `os.Root` only (section 14). |
| `paralleltest`, `tparallel` | Tests call `t.Parallel()` |
| `nolintlint` | Each `nolint` names its linter and gives a reason. The count only goes down (section 14). |
| `staticcheck` | All checks, the style checks too |
| `forcetypeassert`, `errname`, `recvcheck` | Type assertions are checked. Error names and receivers are consistent. In tests, an unchecked assertion is allowed. |
| `perfsprint`, `prealloc`, `mirror` | No slow formatting of numbers, no slice that grows when its size is known. Tests are not checked for slices. |
| `containedctx`, `fatcontext`, `contextcheck` | A struct does not keep a context, and contexts pass down the calls |
| `bidichk`, `gocheckcompilerdirectives` | No hidden text direction marks, and no broken `//go:` lines |
| `godot`, `dupword`, `whitespace`, `misspell` | Comments end with a period, and have no repeated word or misspelling |
| `gofumpt`, `goimports` | Formatting |

The list in `.golangci.yml` has more linters that each find one kind of bug, such as `nilnil`, `musttag` or `copyloopvar`. Each passes with no finding today.

A pure package gets its data from the caller and returns a result. It does no I/O. List each new pure package in the `pure` rule of `.golangci.yml`. Pure code is fast to test, and mutation testing works well on it.

## 5. Coverage

`ci/coverage.json` holds the rules. `ci/cmd/covercheck` applies them.

| Check | Command | Fails when |
|---|---|---|
| Floor | `make cover` | Statement coverage of all packages is under `floorPercent` |
| Changed lines | `make test diff-cover BASE=origin/main` | Under 80% of the code lines that the change adds run in a test |

The floor is just under today's coverage. When coverage goes up, raise the floor in the same change. Lines that are not code do not count: comments, blank lines and declarations.

A child process reports no coverage to the test that started it. Code that only a child runs goes in a small file of its own, listed in `childOnlyFiles`. The changed-line check leaves these files out and names them in its report. An example is `internal/testmcp/child.go`.

## 6. Deep checks

| Check | Command | Fails when |
|---|---|---|
| Mutation testing | `make mutation` | The scores fall under the thresholds of `.gremlins.yaml` |
| Mutation testing of changed lines | `make mutation-changed BASE=origin/main` | The same, for the mutants on changed lines only |
| Mutation testing of one shard | `make mutation-shard SHARD=gateway-1` | Never on its own. `make mutation-merge` adds up the shard reports and checks the thresholds. |
| Fuzzing | `make fuzz FUZZTIME=10m` | A fuzz target finds an input that fails. Set `FUZZ_TARGET`, such as `"./internal/gate FuzzCheck"`, to run one target. |
| Stress | `make stress STRESS=50` | A test fails in one of many runs in random order. Each package has `STRESS_TIMEOUT`, 90m by default, for all its runs. |
| Stress of changed packages | `make stress-changed BASE=origin/main` | The same, for the packages with Go files changed since `BASE` |
| Property tests | `make props RAPID=200000` | A property fails on any of many generated cases |

`ci/mutation-shards.json` splits the packages into shards, so that the release runs them at the same time. The shard with no paths gets each package that no other shard names. Keep the shards near the same size. Move a package to its own shard when its shard takes much longer than the others. A shard with `"parts": N` splits one large package into N shards, `<name>-1` to `<name>-N`. Each part takes some of the package's files. The parts have about the same number of mutants. The tool counts the operators in each file that the mutation tool can change. All parts still run the whole package's tests, so a package with slow tests needs more parts.

Mutation testing changes the product code one small edit at a time. Then it runs the tests. A change that no test notices is a "lived" mutant: a test is missing or too weak. Write the behaviour test that kills it, by the [testing rulebook](testing.md). Do not change the thresholds to pass.

A fuzz failure saves its input in the package's `testdata/fuzz` folder. Commit that file. It then runs as a test in every loop.

Property tests use `pgregory.net/rapid`. In the fast loop each property gets 100 cases. The release gives each 200,000.

A flaky test is a bug in the test or in the code. Fix it. Do not add retries.

## 7. Docs

`ci/docs-lint.json` holds the writing rules. Run `make docs`.

| Rule | Fails when |
|---|---|
| Sentence length | A sentence has more than 20 words. Code is not counted. In HTML, only the alt texts are checked. |
| Banned characters | An em dash or an en dash appears outside code |
| Links | A relative link points to a file that does not exist |
| Tests | A test that a document names in code style does not exist |
| Examples | An example of an edge lacks a line that keeps it safe. `examples` in the file lists the lines. |

`ci/docs-lint-baseline.json` lists the findings from before the rules. It may only shrink. A new finding fails, and so does a baseline entry that you fixed. After you fix one, remove its entry. Never add to the list by hand.

## 8. CI

`.github/workflows/ci.yml` runs on each push and each pull request. It has three tiers. Each tier has a time budget.

| Tier | When it runs | Target time | Maximum time |
|---|---|---|---|
| dev | A push to a branch that is not `main` | 1 minute | 1 minute |
| pr | A pull request into a branch that is not `main`, and a push to `main` | 5 minutes | 15 minutes |
| release | A pull request into `main`, and the Release workflow (section 9) | 30 minutes | 1 hour |

A draft pull request runs no job of its own. Its pushes get the dev tier. Mark it ready for review to start the pr tier.

| Job | Tier | What it runs |
|---|---|---|
| `dev-lint` | dev | `make fmt-check tidy-check lint docs nolint txcheck design workflows shell` |
| `dev-test` | dev | `make fast-changed`: a build, then the short tests of the packages that the push changed |
| `static` | pr, release | `make fmt-check tidy-check lint deadcode vuln docs nolint txcheck design workflows shell` |
| `test` | pr, release | `make test floor`, and on a pull request `make diff-cover` |
| `e2e` | pr, release | `make e2e-types e2e`: the type checks and the browser checks of section 11. On a pull request it uploads the `design-compare` pictures. |
| `audit` | pr, release | `make audit` in the flake's audit shell: the audits of section 13 |
| `nix` | pr, release | `make nix-check`: the flake checks. They build the package and run its tests and the VM tests of the NixOS module. The release tier runs `make nix`, which also builds the package a second time. The two builds must give the same bytes. |
| `quick-mutation-plan` | pr | `make mutation-plan BASE=HEAD^1`: the mutation shards that hold a changed product file |
| `quick-mutation-shard` | pr | `make mutation-changed-shard BASE=HEAD^1` for each shard of the plan, all at the same time |
| `quick-mutation` | pr | `make mutation-changed-merge`: adds up the shard reports and checks the thresholds of `.gremlins.yaml` |
| `quick-stress` | pr | `make stress-changed BASE=HEAD^1 STRESS=3` in two jobs: the changed packages six times in all |
| `quick-fuzz` | pr | `make fuzz-changed BASE=HEAD^1 FUZZTIME=10s`: each fuzz target of the changed packages for ten seconds |
| `quick-load` | pr | `make load`: the load run of section 12 for its short default time |
| `extauthz` | pr, release | `make extauthz`: the hub's scope check behind nginx, with the example of the gateway guide, and behind the pinned agentgateway release. The identity provider is a stub. It fails when a scope or a user is wrong, or a forged header gets through. |

The release tier also runs the full slow checks of section 9. The `quick-` jobs are short runs of these slow checks. They find plain faults early. The release tier does not run the `quick-` jobs. A pull request into a release branch merges when its pr tier passes. The pull request of a release branch into `main` runs the release tier.

Keep each tier in its budget. When a job grows past the budget, split it into jobs that run at the same time. Do not remove a check to get back in the budget.

`.github/workflows/codeql.yml` scans the Go code and the workflows with the `security-and-quality` queries. It runs once the repository is public. Any result fails the job, also a result in code that the pull request did not change. So no alert stays open on `main`. To run the same scan locally, use the CodeQL bundle:

```bash
codeql database create db --language=go --command="go build ./..."
```

```bash
codeql database analyze db codeql/go-queries:codeql-suites/go-security-and-quality.qls --format=csv --output=codeql.csv
```

A value from a request must not reach a path or a log line. Look up a project, then use its stored name, not the request's. Pass text from a request through `logtext.Clean` before you log it.

The `main` ruleset must require these checks to pass, or a pull request can merge with a failure: `static`, `test`, `e2e`, `audit`, `analyze (go)` and `analyze (actions)`. The `quick-` jobs can be required too.

Actions are pinned by commit SHA. Dependabot opens weekly update pull requests for actions, the module and the tools. It waits seven days after a release, so that a bad release can be found and pulled first. Checkouts keep no credentials.

A change to `go.mod` or `go.sum` changes the vendor hash of the Nix package. Set `vendorHash` to `lib.fakeHash` in `nix/package.nix`. Run `nix build`, then copy the hash that Nix prints.

## 9. Make a release

A release is a run of the Release workflow. First write its notes. Copy `docs/releases/TEMPLATE.md` to `docs/releases/<version>.md`, such as `docs/releases/0.3.0.md`. Fill it in by the comments in the template, and merge it. Then open Actions, then Release, then Run workflow. Give a version such as `0.3.0`.

| Job | What it does |
|---|---|
| `version` | Checks the version format, that its tag does not exist, and that its notes file exists |
| `codeql` | Runs `codeql.yml` on the released commit. Any result stops the release. |
| `alerts` | Stops the release while code scanning has an open alert on `main`, from any tool. Fix the alert, or dismiss it with a reason, then run the release again. |
| `ci` | Runs the CI workflow in its release tier: every job of section 8, then the jobs below |
| `release-plan` | Lists the mutation shards and the fuzz targets for the jobs below |
| `mutation-shard` | `make mutation-shard` for each shard of `ci/mutation-shards.json`, all at the same time |
| `mutation` | `make mutation-merge`: adds up the shard reports and checks the thresholds of `.gremlins.yaml` |
| `lighthouse` | `make lighthouse`: Lighthouse on the main portal pages, see section 11 |
| `fuzz` | Each fuzz target for `fuzz_time`, one job for each target |
| `stress` | `make stress STRESS=17` in three jobs at the same time: 51 runs in all |
| `props` | `make props RAPID=200000` |
| `load` | `make load LOADTIME=10m`, the load run of section 12. The report is the `load` artifact. |
| `bench` | `make bench-compare` against the last release tag, the benchmark gate of section 12. With no earlier release, `make bench` only. |
| `draft` | Builds static Linux binaries for amd64 and arm64 with `SHA256SUMS`. Opens a draft GitHub release with them. The notes are the notes file, then GitHub's list of the merged pull requests. |

Read the draft notes, then publish the draft. Publishing creates the tag `v<version>` on the commit that was checked. Tick "Run the checks only" to run every check with no draft.

To change the notes of a published release, edit its notes file and merge it. Then put the notes and the pull request list on the release:

```bash
{ cat docs/releases/0.3.0.md; echo; gh api -X POST repos/Altirix/switchboard/releases/generate-notes -f tag_name=v0.3.0 --jq .body; } > notes.md
```

```bash
gh release edit v0.3.0 --repo Altirix/switchboard --notes-file notes.md
```

The mutation shards are the longest jobs, so they start first. The other slow jobs wait for `static` and `test`. A public repository gets 20 runner jobs at the same time, so the shards must not wait for a runner. The pull request into `main` runs the same jobs. So it shows the time of the release before the release.

The mutation shard jobs of the Release workflow can run on your own machine. Add a self-hosted runner with a label such as `switchboard-release`. Then set the repository variable `RELEASE_RUNNER_LABELS` to `["self-hosted", "switchboard-release"]`.

## 10. Badges

The badges at the top of `README.md` show the latest results on `main`. CI and CodeQL use the workflow badges of GitHub. The others are shields.io endpoint badges, with no outside coverage service.

The Badges workflow (`.github/workflows/badges.yml`) writes them. It runs after each CI run on `main` that passes, and after each Release run.

| Badge | Source | Updated by |
|---|---|---|
| Coverage | The total of `coverage/cover.out` | CI on `main` |
| Mutation score | `test_efficacy` in the Gremlins report `coverage/mutation.json` | Release |
| Lighthouse performance, accessibility | The lowest median score of the pages in `ci/e2e/lighthouserc.json` | Release |

`ci/cmd/badges` turns the reports into one JSON file for each badge. `ci/publish-badges.sh` commits the files to the `badges` branch. Labels and colour steps are in `ci/badges.json`. A report that is missing leaves its badge as it was.

To try the tool locally, run `make test`, then `make badges`. The files go to `coverage/badges`.

The `badges` branch holds only these files. Do not merge it into `main`.

The shields.io badges need a public repository: shields.io cannot read a private one.

## 11. Browser checks

The portal is a web page, so CI also checks it in a browser. `ci/cmd/portaldemo` runs a gateway and its portal with demo data: two projects, samples, two live sessions and a held unit. The checks in `ci/e2e` run against it. With `-fixed` it shows the same pages on each run, for the review sheets.

| Check | Command | Fails when |
|---|---|---|
| Accessibility | `make e2e` | axe finds a WCAG 2.2 AA problem on a portal page, in light or dark mode. A page with a console error also fails. |
| HTML | `make e2e` | The HTML that the server sends for a page breaks a rule of `ci/e2e/.htmlvalidate.json` (html-validate). Trailing spaces from the templates are allowed. |
| Types | `make e2e-types` | `tsc` finds a type error in the specs, with the strict rules of `ci/e2e/tsconfig.json` |
| Fonts | `make e2e` | A glyph of a portal page shows in a font other than Pragmasevka. Or the font does not load. |
| Design match | `make e2e` | A screen of `design/screens.json` lacks an element of its board, or shows an element with a `drift` note ([design/README.md](../design/README.md)) |
| Owner flows | `make e2e` | An owner flow fails through the pages: a project, a host, a claim, or a drain |
| Lighthouse | `make lighthouse` | A main page scores under 90 for performance or best practices, or under 95 for accessibility (`ci/e2e/lighthouserc.json`) |
| Workflows | `make workflows` | actionlint finds a problem in a workflow. With shellcheck on `PATH`, it also checks the scripts in the workflows. |
| Shell scripts | `make shell` | shellcheck finds a problem in a script of `ci/` |

A new portal page gets a line in `ci/e2e/tests/support.ts`. The axe check and the font check then both cover it.
A new screen of `design/screens.json` gets its way in, in `ci/e2e/tests/design-match.spec.ts`.

The `overrides` entry of `ci/e2e/package.json` keeps the axe plugin on the Playwright version of the tests. Without it, two versions of Playwright are installed, and their types do not match.

The checks need Node and the packages of `ci/e2e/package-lock.json`. Run `make e2e-deps` once. `nix develop` gives Node and shellcheck. The flows change the demo data, so they run after the page and design checks.

To run against a browser that you already have, set `CHROMIUM_PATH` for Playwright and `CHROME_PATH` for Lighthouse.

`make screenshots` makes the pictures in `docs/screenshots` from the demo data. `ci/e2e/screenshots.json` lists each picture: its page, its size and its colour scheme. A phone picture names a Playwright device, such as `iPhone 17`, and shows one screen. The others are full pages at twice the scale. Run it after a change to a page. Each run changes the files a little: the demo data has a random folder and the time of the run.

To compare a page with its board and with the base commit, run `make design-review`. It writes one review sheet per screen in `design-review/`: Before, After and Board, in light and dark, with the changed areas outlined. Give its arguments in `ARGS`, for example `make design-review ARGS="-screens hosts,sessions"`. [design/README.md](../design/README.md) has the details.

## 12. Performance tests

Three kinds of tests check that the gateway stays correct and fast under load.

| Check | Command | Fails when |
|---|---|---|
| Contention tests | `make test` | Many clients at the same time break the session cap, lose a reply, or make the gateway hang |
| Benchmark gate | `make bench-compare BASE=origin/main` | A benchmark is slower, or uses more memory, than `ci/bench.json` allows. The release compares with the last release. |
| Load run | `make load` | The load run of `ci/load.json` gets a wrong reply, is too slow, or leaves something behind |

The contention tests are in `internal/gateway/contention_test.go`. They are normal tests, so they run in each loop and in `make stress`.

`make bench` runs the benchmarks of this tree. `make bench-compare` also runs the benchmarks of `BASE` in a worktree. It then compares the medians with `ci/cmd/benchcheck`, and writes a benchstat report to `coverage/benchstat.txt`. Memory counts do not change from one machine to the next, so their limits are narrow. Time changes on shared CI machines, so its limit is wide. A benchmark that only one side has does not fail. A new benchmark goes in a `*_bench_test.go` file.

`ci/cmd/loadtest` runs a gateway in its own process with the race detector. Workers open sessions, send calls, cancel slow calls, and delete or drop their sessions. The gateway refuses and evicts sessions at its cap, and drains once. When every session has ended, the run checks these:

- No reply was wrong. A refusal at the cap and an end under the client are correct replies.
- The 99th percentile of the echo calls is under its limit.
- The goroutines, open files and heap are back near their counts from before the run.
- No server process is still running, and no session folder is left.

CI runs it for its short default time. The release runs it for ten minutes. To run it for a different time, set `LOADTIME`, for example `make load LOADTIME=2m`. The report is `coverage/load.md`.

Do not raise a limit to make a check pass. Find the cause first. If the change is correct and costs more, raise the limit in the same pull request and say why.

## 13. Audits

These checks audit the project, not only the Go code. The tools come from the `audit` shell of the flake, at the versions of `flake.lock`. Run them all with `nix develop .#audit --command make audit`.

| Check | Command | Fails when |
|---|---|---|
| Nix lint | `make nix-lint` | statix finds an anti-pattern, deadnix finds an unused binding, or a Nix file is not formatted with nixfmt |
| Workflow security | `make audit-workflows` | zizmor finds a risk in a workflow or in `dependabot.yml`, with the rules of `.github/zizmor.yml` |
| Secrets | `make secrets` | gitleaks finds a secret in a commit of the history, or in a file of the tree |
| Dependencies | `make osv` | osv-scanner finds a known vulnerability in `go.mod`, `tools/go.mod` or `ci/e2e/package-lock.json` |

`make vuln` checks only the Go code paths that run. `make osv` checks every dependency, the tools and the npm packages too.

zizmor asks GitHub if each pinned SHA is a real commit of its action. That needs `GH_TOKEN`. Without a token, run `make audit-workflows ZIZMOR_FLAGS=--offline`.

To format the Nix files, run `nix develop .#audit --command nixfmt flake.nix nix/*.nix nix/*/*.nix`.

To silence a zizmor finding on one line, add `# zizmor: ignore[<audit>]` and say why in the comment above.

## 14. Security rules

These rules keep the boundaries of Switchboard safe. Follow them in each change. Review checks the rules that no tool checks.

| Rule | Why | How it is checked |
|---|---|---|
| The count of lint suppressions only goes down. | A suppression hides a finding. A new one needs a reason that review agrees with. | `make nolint` fails above the maximum of `ci/nolint.json`. It also fails below it, until you lower the maximum. |
| Each kind of outside input has one validator. Each boundary that takes the input uses it. | Two checks of one input drift apart, and an attacker uses the weaker one. | Review. The validators are `names.Valid`, `gate.ValidBranch`, `store.ValidName`, `units.ValidID` and `gitx.CheckRepo`. For example, the gateway and the relay both use `gitx.CheckRepo`. |
| Every read of outside input has a bound. | A peer must not make the process hold an input of any size. | `forbidigo` refuses `io.ReadAll` and the `ReadString` and `ReadBytes` of `bufio.Reader`. Use `guard.ReadAll` or a bounded line reader. |
| Every child process gets an explicit environment. | A nil environment gives the child the secrets of the gateway. | `forbidigo` refuses `exec.Command` and `exec.CommandContext`. Use `guard.Command` or `guard.Detached`. To pass the environment on, give `os.Environ()`. |
| A secret is never an identifier. Nothing that leaves the host holds a secret. | Commits, file names, records, events, audit rows, addresses and logs are copied and kept. | Review, and tests such as `TestTheSecretSessionIDIsWrittenNowhere`. For example, records name a session by its handle, never by its secret session id. |
| A root helper never lets a later step resolve a path through a folder that the unprivileged side can write. | The unprivileged side can swap the folder for a link between the check and the use. | `forbidigo` refuses the `os` calls that change files in the runner, and a raw connection. Use an `os.Root` and `sidecar.Dial`. Review checks what systemd resolves, such as `ReadOnlyPaths`. |
| A transaction of the state store starts no process, no request and no second transaction. | The store has one connection. Slow work holds up all others, and a second transaction waits for the first for ever. | `make txcheck` follows the calls out of each transaction. `ci/txcheck.json` lists what it may not reach. |
| Git runs only listed commands with a session's work tree. | A session can make a repository in there. Some commands start git in it, with the config of the session. | `gitx` refuses each command that `treeCommands` does not list. Add one only after you know what it starts. |
| A change of the owner runs to its end when the browser leaves. | A change has more than one step. A stop between two steps leaves a key or a session that must be gone. | The portal cuts each change loose from its connection. `TestAChangeGoesOnToItsEndWhenTheOwnerLeaves` checks it. |
| A page of a peer acts on that peer only. | A peer chooses the names on its page, and a name can lead an address to another host. | The hub refuses such a page. Two tests fill each page of `pageTypes`: `TestEachAddressOnAPeersPageIsOfThatPeer` and `TestNoNameOfAPeerLeadsAnActionToAnotherHost`. |
| A proxy passes only the headers that a list names. | The edge can add a header with the owner's sign-in, and the far side can be hostile. | `forbidigo` refuses a new `httputil.ReverseProxy`. The lists are in `internal/portal/proxyheaders.go`. |
| A check over git history says which commits it covers. The push gate checks every new commit. | A check of the last commit only lets an earlier commit of the same push through. | Review, and the tests of `internal/gate`. |
| Prefer one streaming git process for each request to one process for each object. | A process for each object is slow on a large repository. | Review. Add a benchmark with each new git read. `make bench-compare` checks the limits of `ci/bench.json`. |
| Fix a bug at its shared cause, with one test there. A change that replaces code deletes the old path in the same pull request. | A fix for each caller misses the next caller. An old path that stays is code that nobody tests. | Review, and `make deadcode`, which must stay empty. |
| Parallel work owns disjoint packages. Shared contracts are read-only unless the owners agree first. | Two people or agents that change one contract at the same time break each other. | Review. Shared contracts are the exported APIs that other packages use, the config formats and the decisions of `docs/design.md`. |

### Faults that must not come back

Each of these faults was in a release or close to one. Its test keeps it out. `make docs` fails when a test in this table is gone. Thus nobody can remove one without a change of this table.

| Fault | Test |
|---|---|
| A repository in a session's work tree ran a command as the gateway's user. | `TestAGitRepositoryInTheWorkTreeRunsNothing`, `TestASessionsWorkTreeGetsOnlyTheCommandsThatStartNoGitInIt` |
| A session's process could run while a save read its files. | `TestNoUnitStartsInAPause`, `TestAPauseOfASessionThatDoesNotFreezeReadsNothing` |
| After a crash, a save could start while a process of the session still ran. | `TestASaveAfterAGatewayCrashWaitsUntilTheRunnerStoppedTheServer`, `TestASessionThatEndsAfterAKillOfTheRunnerIsSavedOnceItsUnitsStopped`, `TestASessionWhoseServerEndedIsNotSavedWhileItsSidecarRuns` |
| The gateway or the root runner followed a link to another socket. | `TestDialSidecarDoesNotFollowALink` |
| A page of a peer could change the hub or another peer. | `TestAPeersPageCanChangeNothingOnAnotherHost`, `TestAPeersPageCanChangeNothingOnAnotherPeer` |
| A header of the owner's sign-in reached a display. | `TestASidecarGetsAndGivesOnlyTheHeadersOfAWebSocket` |
| Made-up tokens reached the identity provider without a limit. | `TestAFloodOfBadTokensStopsBeforeTheProvider` |
| A session's secret id was in a commit, a file name or a log. | `TestTheSecretSessionIDIsWrittenNowhere` |
| Two locks in another order held a session for ever. | `TestARestartDuringTheBindsOfACallDoesNotHangTheSession` |

The VM tests in `nix/tests` keep the isolation of the units: their users, ports, processes and files.

When a review finds a fault, ask first which rule above would have caught it. Fix the shared cause, and add its test. If the fault is of a new kind, add a rule here with a check that a tool runs.
