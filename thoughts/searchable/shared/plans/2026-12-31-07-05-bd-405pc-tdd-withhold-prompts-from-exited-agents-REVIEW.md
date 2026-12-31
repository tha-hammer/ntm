# Plan Review Report: Withhold startup prompts from agents that exit at launch (bd-405pc)

- **Plan**: `thoughts/searchable/shared/plans/2026-12-31-07-05-bd-405pc-tdd-withhold-prompts-from-exited-agents.md`
- **Reviewed against**: `main` at `70cbb828`, 2026-12-31
- **Verdict**: **Needs Major Revision.** The design is right: the shell reports the launch, and spawn
  waits for it. Three critical gaps remain. Each has a small fix, and all of the fixes below were
  built and run in a scratch copy.

Settled by the user and not reviewed: exit code 1 if any agent exits at launch; `ntm add`
(bd-ku9ur); `--robot-spawn` (bd-m4rog). Also out of scope: the resilience monitor's active-pane
guard, and context rotation.

"Confirmed" below means the failure was reproduced by running the plan's exact code.

## Review Summary

| Category | Status | Issues |
|---|---|---|
| Contracts | ❌ | C1, W1 |
| Interfaces | ⚠️ | C1 (the `skip` parameter) |
| Promises | ❌ | C1, C2, W2, W4 |
| Data Models | ⚠️ | W1 (verdict overwritten by a later read) |
| APIs (CLI, JSON, exit code) | ❌ | C1, W1, W5 |
| Workflow Closure | ❌ | C1 (assign phase), C3 |
| Test-Spec Quality | ⚠️ | C3, W6, W7 |

---

## Critical Issues (must be fixed before implementation)

### C1. With `--assign`, spawn still types into the shell of an agent that has exited. Confirmed.
- **Where**: the plan's `spawn.go` hunk `@@ -2641,8 +2651,42 @@` (`exitedPanes` is filled once), and
  every use of `exitedPanes`, `skip` and `SkipPaneIDs`. The plan's section 2 says "The state is read
  again before each prompt". That is not true of the init prompt or the work prompt.
- **Why it happens**: the set is computed right after setup, about 2 to 4 s after launch when there
  is no user prompt. The assign phase then waits up to `--ready-timeout` (60 s by default). An agent
  that exits in that time is not in the set. Its shell prompt can look idle: the classifiers
  accept a trailing `>`, and for Claude panes also `❯`.
- **Evidence**: Codex stand-in that exits 6 s after launch, shell prompt `> `, `--assign
  --init-prompt=INIT-MARK --json`. Result: the dead pane showed `> INIT-MARK` and
  `-sh: 2: INIT-MARK: not found`. JSON said Codex was `running`, `agents_reached` was 2, and the
  exit code was **0**. This is the bug the plan exists to fix.
- **Amendment**
  1. Put the final loop in a closure, `checkLaunches()`. It reads each launched pane's state and
     sets `agent.launch`, `auditAgentsExited` and `launchErr`. It has no other side effects.
     Warnings and the rate-limit record stay outside it.
  2. Replace `skip map[string]bool` with `skip func(paneID string) bool` in `waitForAgentsReady`,
     `sendInitPromptToReadyAgents`, `collectReadyAgentPanes` and `runAssignmentPhase`. Replace
     `SkipPaneIDs` with `SkipPane func(string) bool` in `AssignCommandOptions`; nil means "skip
     none". Pass `hasExited`, which calls `checkLaunches()` and answers for that pane.
  3. `hasExited` must answer only for panes **this spawn launched**. Reading `@ntm_launch` for every
     pane would be wrong: in a reused session, an agent relaunched by the monitor or `ntm respawn`
     keeps an old `exited` value, and a healthy agent would be skipped.
  4. Call `checkLaunches()` again after the assign phase, in both output modes. In JSON mode, refresh
     `paneResponses[i].Status` before `printResponse(combinedResult)`.
  5. In `waitForAgentsReady`, return early when `agentCount == 0`; `len(skip)` no longer exists.
  6. In `cli_helpers_extra_test.go`, pass `func(string) bool { return false }`, not `nil`.
- **Test**: add a case to test 10 with `"claude": "sleep 6\n" + standInExits`. Expect no INIT-MARK in
  the dead pane, `agents_reached` 1, status `exited`, exit code 1.
- **Result with the amendment**: all of those held, and test 10 still passed.

### C2. Moving `RecordSuccess("openai")` erases rate limits recorded during the wait. Confirmed regression.
- **Where**: the removed lines at `spawn.go:2361-2366`, and the added block inside hunk
  `@@ -2641,8 +2651,42 @@`. The plan's section 4 table marks this change "No" for visible effect.
- **Why it happens**: spawn loads `.ntm/rate_limits.json` once, before launching. Today it saves
  within milliseconds of each launch, before the session monitor starts. The plan saves after setup,
  which with `--stagger` can be minutes later. The monitor writes the same file when an agent hits a
  limit (`internal/resilience/monitor.go:588`, `:606`). The late save writes back the old copy.
- **Evidence**: two Codex stand-ins, `--stagger=6s`; the file was given `total_rate_limits: 7` while
  spawn waited. Current code kept 7. The plan's code wrote **0**. The next spawn would then ignore
  the cooldown.
- **Amendment**: after setup, count the Codex agents that did not exit. If there are any, load a new
  `RateLimitTracker` from `dir`, record that many successes, and save once. If loading fails, warn
  and do not save. Result with the amendment: 7 kept, 2 successes recorded.
- **Test**: in test 9, have the healthy stand-in write a `rate_limits.json` with `total_rate_limits`
  set when it starts, and check after spawn that the value is still there. Test 9 needs a second,
  healthy Codex for this, because an exited Codex records no success and so saves nothing.

### C3. The change breaks four existing integration tests that the plan does not mention. Confirmed.
- **Where**: `tests/integration/cli_tmux_test.go:33`, `:114`, `:178` use `claude = "/bin/true"`.
  `tests/integration/rest_integration_test.go:349`, `:391`, `:868` use the default `claude` command,
  which is missing on a machine without Claude. `CreateTestSession`
  (`tests/testutil/session.go:83`) fails the test on a non-zero exit.
- **Evidence** (`NTM_INTEGRATION_TESTS=1`, Claude not on PATH):

  | Test | Current code | Plan's code |
  |---|---|---|
  | `TestCLISpawnSendAndStatus` | pass | **fail** |
  | `TestCLIAddCommand` | pass | **fail** |
  | `TestCLIKillCommand` | pass | **fail** |
  | `TestRESTPaneOutput` | pass | **fail** |
  | `TestRESTSessionsWithLiveTmux`, `TestRESTFullSessionFlow` | fail (other cause) | fail, now at spawn |

  These suites are opt-in, so a default `go test ./...` does not show the breakage.
- By reading only: `tests/e2e/ollama_test.go:209` uses `sleep 2` and then exits, so its
  `AssertCommandSuccess` on spawn should fail too. It needs `OLLAMA_E2E` and was not run.
- **Amendment**: add these files to "Files touched" in Behavior 2.
  - `cli_tmux_test.go`: change `/bin/true` to `/bin/cat`. Checked: all three pass on the plan's code.
  - The three REST tests: pass a config whose `claude` is `/bin/cat`.
  - `tests/testutil/session.go:255-257` (`CreateNTMConfig`): change `echo ...` to `cat`.
  - `ollama_test.go:209`: change `sleep 2` to `sleep 300`.
  - Add the opt-in integration run to "Rollout and verification" step 2.

---

## Warnings (should be fixed)

### W1. An early exit is forgotten if the agent is relaunched before spawn ends. Confirmed.
- **Where**: the first-wait `return` in hunk `@@ -2383,6 +2384,14 @@`, and the final
  `GetLaunchState` loop. "Known limits" says rerunning the line from history "is harmless".
- **Evidence**: Codex exited at launch and was relaunched from shell history during an 8 s stagger.
  Spawn had already dropped its prompts. The final read said `running`, so spawn reported `running`
  and exited **0**, although a healthy agent had been given nothing. On current code it got its prompt.
- The other direction, a monitor relaunch, uses the untracked command, so the pane stays `exited`.
  That report is correct, because its prompts really were withheld.
- **Amendment**: keep the verdict. Add `var withheld sync.Map` beside `launchedAgents`. Store the pane
  when the first wait returns `exited`, and when `checkLaunches` sees `exited`. `checkLaunches` treats
  a stored pane as `exited`. This replaces the Refactor note "The goroutines share no new state".
  Result with the amendment: status `exited`, exit code 1.

### W2. The 15 s limit is too short for this user's shell under load. Measured.
- **Where**: `agentLaunchTimeout`, the "Time limits" table, tests 3, 4 and 7.
- **Evidence**: eight new zsh panes with the user's theme, plugins and nvm took **17.7 s** to reach
  the launch line at a load average of 36. A single first start took 10.5 s. After 15 s the state is
  `unknown`, the prompts are typed, and an agent that then fails leaves them to the shell.
- **Amendment**: use 30 s, the same as the existing idle wait. Only a pane that never reports waits
  longer. Update the table (32 s for a slow shell), the property's 17.2 s limit, and the three
  cases in test 3 that name 15 s or 14.9 s.

### W3. `eval` is simpler than trimming, and closes a listed limit. Confirmed.
- **Where**: `TrackLaunch` in `session.go`; the "Known limits" item about `#` comments.
- **Evidence**, with the plan's line: a template ending in `# note` stays `running` after the agent
  exits (sh, bash, and the user's zsh setup). A template ending in `&` is a syntax error in sh and
  bash, so nothing is launched; it works today. A command ending in `\;` swallows the report.
- **Amendment**: replace the `TrimRight` line with `"; eval " + ShellQuote(cmd) + "; "`. Checked in
  sh, bash and themed zsh, with `;`, `&`, `#`, an alias, `exec` and a missing command: all correct.
  Add "trailing comment" and "trailing ampersand" to test 1, and delete the limit. The cost is that
  quotes in the line show as `'\''`.

### W4. An agent that exits during the idle wait still holds spawn for up to 30 s. Measured.
- **Where**: `waitForPaneAgentIdle` (`spawn.go:4709`), which the plan leaves unchanged. The "Time
  limits" table says an exited pane "is finished within about 0.1 s of the exit".
- **Evidence**: an agent that exited after 4 s kept spawn busy for 33 s.
- **Amendment**: in that loop, return false when `tmux.GetLaunchState(paneID)` is `exited`. Spawn then
  took 5 s. Correct the table: during a stagger the pane is still held until its delay ends.

### W5. The new error text makes ntm mark the calling agent's own pane as failed. Confirmed.
- **Where**: `errAgentExited = errors.New("agent exited during launch")`.
- **Evidence**: `internal/robot/patterns.go:158` treats `agent exited` on any agent's screen as an
  error state. An agent that runs `ntm spawn` prints this text in its own pane, and the pattern
  matched it. "exited during launch: cod in pane 2" did not match.
- **Amendment**: use `exited during launch`, and update the strings in tests 9 and 11.

### W6. The test command can hit Go's 10-minute limit.
- **Where**: "Rollout and verification" step 2, `go test -short ./internal/cli ...`, with no `-timeout`.
- **Evidence**: 564 existing `internal/cli` tests took 488 s on current code and 785 s on the plan's
  code, at load averages of 25 to 47. The new tests add about 140 s. Part of the difference is noise:
  one test varied from 8 to 54 s on the **same** code. On a repeat run most spawn tests
  took about 2 to 3 s longer, as expected.
- **Amendment**: add `-timeout 30m` there. `.github/workflows/ci.yml:135` runs `./...` with `-race`
  and no `-timeout`, so check that job's time for `internal/cli` before merging.
- Test 5 is the slowest, at 34 to 48 s. Part of it is probably the 30 s idle wait for an agent type
  the parser does not know. A stand-in screen that reads as idle would shorten it.

### W7. Gaps in the tests
- None of the 12 tests catches C1, C2, W1 or W4. Add the tests named above.
- `resume --spawn --json` has no test. It was run by hand and is right: `success: false`, the error,
  and exit code 1. Text-mode spawn lines come before the JSON on stdout, as they do today.
- Nothing checks that the manifest keeps the plain command. By reading, it does (`safeAgentCmd`).

### W8. Statements in the plan to correct
- Ctrl-Z reports `exited` in sh, bash and zsh, because the shell moves on. Add it to "Known limits".
- State in `TrackLaunch`'s comment that `@ntm_launch` is only valid for the spawn that set it. Other
  relaunch paths do not update it.

---

## Contract Review
- ✅ `GetLaunchState` never returns an error, and tmux errors read as `unknown`. A closed pane
  reads as `exited` (tmux 3.5a).
- ✅ `TrackLaunch` failing aborts the spawn. This is right: a stale `exited` left in place would be
  worse, and the launch keys would very likely fail too. tmux 3.0+ is already required by `ntm doctor`.
- ❌ C1. ⚠️ W1.

## Interface Review
- ✅ Package functions match the existing `@ntm_*` helpers. bd-ku9ur and bd-m4rog can reuse them.
- ⚠️ A map computed once is the wrong type for a state that changes (C1).

## Promise Review
- ✅ Every wait has a limit. Killing the session in the middle ended spawn in 3 s.
- ✅ No code path returns early between setup and the end because of the new error. Manifest saving
  and monitor start come before the wait. Agent Mail registration, hooks and events run as before.
  The JSON response is printed once.
- ❌ C1, C2. ⚠️ W2, W4.

## Data Model Review
- ✅ One three-value status, not a pair of flags. Each value traces to a stated behavior.
- ⚠️ W1: a decision already acted on is replaced by a later reading.

## API Review
- ✅ `errors.Join(errJSONFailure, launchErr)` follows `send.go:1219`; `Execute` handles it.
- ✅ `resume` recognises the partial failure in both output modes.

## Workflow Closure Review
- ✅ Tests start at `Execute`, use real tmux, and `privateTmux` fails rather than skips.
- ❌ The chain stops at `sendStartupPrompt`. The assign phase is a second place that types, and it is
  not in the chain (C1).

## Test-Spec-Quality Review
- ✅ The red steps are real and specific. The property is tied to the timing rule. Skipped
  properties have a reason.
- ⚠️ W7.

## What reads the launch line or the pane
| Reader | Result |
|---|---|
| Manifest, monitor relaunch | Use the plain command. No change. |
| Respawn, smart restart, session restore, checkpoint restore, `ntm add`, `--robot-spawn` | Build their own command from config or saved state. No change (read, not run). |
| `determineAgentState`, robot pattern library | 8 agent and shell screens × 5 agent types: the same answer with the old and new line. |
| `ntm health` progress stage | `health.go:454` matches the word "running", so it can add 0.3 to "working" while the line is on screen. Cosmetic; no action. |
| A stale `@ntm_launch` | Only spawn and `resume --spawn` read it, so nothing is misled today. See C1 item 3. |

---

## What was run
Private HOME, config and tmux server for each test run; `cass` and `cm` not on PATH. tmux 3.5a.

| Check | Result |
|---|---|
| Plan's diffs on HEAD | All 6 apply with no fuzz (`patch` on file copies); `gofmt` and `go vet` clean; builds |
| 12 new tests, plan's code | 12 pass (closure tests 139 s in total, load about 19) |
| 8 closure tests, current code | 8 fail |
| 564 existing `internal/cli` tests, both versions | 560 pass, the same 4 fail on both |
| `internal/tmux -short`, both versions | Same single failure on both (`TestListClientActivity_RealClient`) |
| `internal/resilience -short`, both versions | 58 pass on both |
| Integration tests, both versions | C3 |
| Lifecycle, randomize and multi-session e2e tests, both versions | 1 passes and the same 3 fail on both. The failures are in this environment, so they show little |
| Prototype of C1, C2, W1, W3, W4, W5 | The 12 tests pass (15 s limit kept), and the reproductions above are fixed |

The four failures on both versions are `TestClosure_CodexToldOnceAcrossHookAndNudge`,
`TestClosure_CodexHookNotRunStillNudged`, `TestRespawnWithPaneFilter` and
`TestRunSessionMonitorLoop_OrganicDeathHUPSurvivor`. The author listed the first three.

The final form of the C1 amendment (a `skip` function) was rerun with 5 of the affected
`internal/cli` tests, the 2 `TestTrackLaunch` tests and the C1 reproduction, not with all 12.

**Author's claims.** The 12 passes, 8 failures and three known failures were reproduced. The logs of
the nine breakages show the failing tests the plan lists; the breakages were not rerun. These did not
hold: that the state is read before each prompt (C1), that moving `RecordSuccess` has no visible
effect (C2), that rerunning from history is harmless (W1), and the 0.1 s figure (W4).

**Not verified**: a real Claude or Codex under the new line; fish (not installed); tmux over ssh;
macOS; other tmux versions; `-race` (the author's result was not repeated); `internal/robot`
tests, whose package this change does not touch; the user's complete `.zshrc`, which
was replaced by a copy with its theme, most plugins, atuin and nvm.

## Decisions made without the user
- The command suggests creating and syncing `bd` issues. The brief forbids it, so none were changed.
- No subagents were used.
- W2's 30 s and W3's `eval` are recommendations. Neither needs the user's approval, but both show:
  a longer wait for a pane that never reports, and more quoting in the launch line.

## Suggested issues (not created)
- `resume --spawn --json` prints spawn's text lines on stdout before its JSON (already the case today).
- `TestRESTSessionsWithLiveTmux` and `TestRESTFullSessionFlow` fail on current code.

## Suggested Plan Amendments
```diff
# Behavior 1
~ TrackLaunch: eval the quoted command instead of trimming ";"            (W3)
+ Test 1: "trailing comment", "trailing ampersand"                        (W3)
# Behavior 2
~ Final loop becomes checkLaunches(); run it again after the assign phase (C1)
+ withheld sync.Map: an exit, once seen, stays                            (W1)
~ Reload rate_limits.json before recording Codex successes                (C2)
~ agentLaunchTimeout 15 s -> 30 s, with the table and tests 3, 4, 7       (W2)
~ waitForPaneAgentIdle returns when the agent has exited                  (W4)
~ Error text "exited during launch"                                       (W5)
+ Files touched: tests/integration, tests/testutil, tests/e2e/ollama_test (C3)
# Behavior 3
~ skip map -> skip func(paneID) bool, for panes this spawn launched       (C1)
+ Test 10: an agent that exits during the ready wait                      (C1)
# Rollout
~ Step 2: -timeout 30m, and the opt-in integration tests                  (W6, C3)
```

## Approval Status
- [ ] **Ready for Implementation**
- [ ] **Needs Minor Revision**
- [x] **Needs Major Revision** - C1, C2 and C3 must be resolved first
