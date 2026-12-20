# Testing rulebook

These rules apply to every test in this repository. Review checks them. A test that breaks a rule is a defect, and you fix it like code.

Test code is production code. It gets the same review, lint, names and comments as the code it tests.

## 1. Test behaviour, not implementation

| Rule | Do | Do not |
|---|---|---|
| 1.1 Test what a user or caller can see. | Assert on the HTTP response, the returned value, the file written, the event sent. | Assert on private fields, call order, or how a helper is used. |
| 1.2 Treat the code as a black box. | Drive it through its public entry: the HTTP handler, the exported function, the package's main function. | Call an internal helper only to reach a branch. Reach the branch through the entry. |
| 1.3 Do not pin literal values of look or layout. | Check that all buttons of one role share one colour. Check that a point sits at the height its axis gives. | Check that a button is red. Check that a chart is 800 units wide. |
| 1.4 Check against one source of truth. | Compare to the axis, the token, the constant or the formatter that the code uses. | Copy a value from the code into the test. |
| 1.5 Do not test trivial code. | Test a rule, a decision, a calculation or a contract. | Test a getter, a constant, or a struct literal. |

When a value changes on purpose, no test must change with it. If a test fails after an intended change of look, rule 1.3 or 1.4 is broken.

## 2. One behaviour per test

| Rule | Detail |
|---|---|
| 2.1 Each test checks one behaviour. | The test name says that behaviour as a sentence, for example `TestChartZeroSitsOnTheBaseline`. |
| 2.2 A failure names the behaviour. | When the test fails, its name and message tell what broke. You do not read the body to know. |
| 2.3 Table tests hold one behaviour. | Each row is a case of the same behaviour. Use `t.Run` with a name for each row. |

## 3. Arrange, Act, Assert

Write each test in three parts, in this order. Put one blank line between the parts.

1. Arrange: make the inputs and the state.
2. Act: do the one action under test. This is usually one line.
3. Assert: check the result.

Do not act again after the assert part. A second action is a second test.

## 4. DAMP, not DRY

Tests use descriptive and meaningful phrases (DAMP). A reader understands a test without other files.

| Rule | Detail |
|---|---|
| 4.1 Put the inputs in the test. | Write the config, the times and the values in the test body. Repeat them in each test when you must. |
| 4.2 Helpers hide noise, not meaning. | A helper may parse output or read an API. It must not choose the inputs or the expected result. |
| 4.3 Expected values are plain. | Write the expected value. Do not compute it with the same logic as the code. |

## 5. Determinism and independence

| Rule | Detail |
|---|---|
| 5.1 The same code gives the same result. | Use fixed times, fixed seeds and fixed data. Do not use the wall clock, unless the code under test reads it. |
| 5.2 Do not sleep. | Wait for an event, a channel or a condition. `make lint` refuses `time.Sleep` in tests. |
| 5.3 Each test makes its own state. | Use `t.TempDir()` and a new server for each test. Tests do not share files, servers or globals. |
| 5.4 Tests run in any order and in parallel. | Call `t.Parallel()`. A test must not need another test to run first. |
| 5.5 Do not depend on order that is not a contract. | When the code does not promise an order, sort before you compare. |
| 5.6 Do not depend on the host's tools. | A test that needs a command to run makes the test binary that command, with `internal/testcmd`. Do not run `cp`, `sleep` or a shell script. A build sandbox does not have the tools where a CI runner has them. `testcmd.Tools` has `exit`, `write` and `wait`. A package adds its own commands, as `internal/render` does. |
| 5.7 Use the shared helpers for git. | A test that needs a repository makes it with `internal/gittest`. `gittest.Remote` makes a bare remote with one commit on main. `gittest.Run` runs git and ends the test when git fails. Do not copy these helpers into a package. |

## 6. Architectural boundaries

| Rule | Detail |
|---|---|
| 6.1 Test a package through its own interface. | A test of the portal goes through HTTP. A test of the config goes through `ParseConfig`. |
| 6.2 Fake only at a boundary. | Replace the network, the clock, a child process or the file system. Do not replace a type inside the package. |
| 6.3 Pure packages get pure tests. | A pure package takes data and gives data. Its tests need no server, file or fake. |
| 6.4 Pin the wire between the hub and a peer. | `internal/portal/testdata/contract.txt` holds the JSON shape of each type between them. A change of a shape fails `TestTheWireContract`. After a change on purpose, run it with `-update` and review the diff. |

## 7. Speed

| Rule | Detail |
|---|---|
| 7.1 A unit test runs in milliseconds. | Make the slow part small. For example, give a small chart, a short range or a small file. |
| 7.2 Slow tests have a home. | Fuzz and stress tests run in the release jobs (developer guide, section 6). So do load and soak tests (section 12). |
| 7.3 A test binary that runs as a child ends with `syscall.Exit`. | With the race detector, `os.Exit` sleeps one second, so that late race reports can print. A test that starts many children then takes seconds. See `internal/testmcp`. |

## 8. Sad paths

Every behaviour has a test for its failure cases, not only for success.

| Case | Example |
|---|---|
| Empty input | A chart with no history still has a scale. |
| Missing or bad field | A config without `portal.listen` is refused. |
| Out of range | An unknown range falls back to the default. |
| Too large | A body over `maxBody` is refused. |
| Hostile caller | A request for a path outside the project is refused. |
| Failure part way | A child that exits during a call gives an error to the caller. |

## 9. Mutation testing

Mutation testing (developer guide, section 6) shows lines that no test checks.

- A lived mutant shows a missing behaviour test. Add a test that a user would want, by these rules.
- Do not add a test only to kill a mutant. If the only test that kills it pins a literal, leave the mutant alive.
- A mutant in look or layout padding is often of this kind. Say so in the pull request.
