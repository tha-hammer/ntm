# Withhold startup prompts from agents that exit at launch: TDD Implementation Plan (bd-405pc)

Written against `main` at `70cbb828`. All line numbers are for that commit.
Amended on 2026-12-31 after a review. "How each review finding was resolved", near the end,
says where each finding was dealt with.

## Overview
`ntm spawn` types an agent's launch command into a shell and then types prompts into the
same pane. If the agent exits at launch, the prompts run as shell commands, and spawn
reports success.

After this change the launch line itself records in tmux when the agent starts and when
it returns. Spawn reads that record. It types nothing until the agent has stayed up for
2 seconds, checks again before every prompt it sends, and reports `running`, `exited` or
`unknown` for each pane. An exit that spawn has seen is final. If any agent exited, spawn
finishes its work for the others and exits with code 1.

## Current State Analysis
- The launch is typed at `internal/cli/spawn.go:2357`. Only a tmux error counts as a failure.
- One goroutine per pane then sends up to four prompts. The bootstrap (`:2413`), CASS
  (`:2425`) and recovery (`:2440`) prompts wait a fixed 150, 500 and 300 ms. A staggered user
  prompt sleeps for its delay (`:2468`). A normal user prompt waits up to 30 s for an
  idle-looking screen and is then sent anyway (`:2478`), on purpose (#158).
- With `--assign`, spawn then waits up to `--ready-timeout` (60 s by default), and types an
  init prompt and work. This is a second place that types into panes. A dead pane whose shell
  prompt looks idle gets both. One that doesn't look idle makes spawn wait the whole time.
- `PaneResponse.Status` (`internal/output/schema.go:82`) is never set by spawn.
- `RecordSuccess("openai")` (`:2361`), the "Agent started" webhook (`:2694`) and
  `NTM_SPAWN_SUCCESS=true` (`:2890`) do not depend on whether the agent started.
- The session monitor writes `.ntm/rate_limits.json` too, when an agent hits a limit
  (`internal/resilience/monitor.go:588`, `:606`). Spawn loads that file once, before launching.

### Key Discoveries
- **Reproduced end to end on the current code.** The dead pane showed
  `$ register with agent mail...` / `-sh: 2: register: not found`, then the same for the
  CASS, recovery, user, init and handoff text.
- **Polling the process cannot answer the question alone.** Before the command begins, the
  shell has no child, just as after a failure. A shell's startup files also start and stop
  children. A rejected Codex can come and go between two polls.
- **The shell can report it.** tmux probe (3.5a, private server): with
  `<set running>; <launch command>; <set exited>`, the pane option read `exited` after
  `false`, an unknown command, a missing folder and `codex --no-such-flag`, and stayed
  `running` for `cat`.
- For a pane that has closed, `display-message` and `show-options -q` both **succeed with
  empty output**, so "pane gone" must be read from an empty `#{pane_id}`, not an error.
- What a command template ends with matters. A `;` or `&` before the second report is a
  syntax error, and a `#` comment hides the report. Passing the command to `eval` as one
  quoted word avoids all three.
- Measured rejection times on this machine: `claude --no-such-flag` 55 ms, `codex` 148 ms
  (through its Node wrapper; the research measured about 40 ms).
- Eight new zsh panes with the user's theme and plugins took 17.7 s to reach the launch line
  at a load average of 36 (measured in the review).
- Existing patterns to follow: `errJSONFailure` (`internal/cli/util.go:802`) for "the JSON is
  already printed, exit non-zero"; `@ntm_*` pane options (`internal/tmux/session.go:686`);
  `closureEnv.privateTmux` and stand-in agents (`internal/cli/agent_hook_test.go:1077`, `:1174`).

## Design decisions (the five questions)

### 1. The signal
The launch line becomes:

```
'/usr/bin/tmux' set-option -p -t '%5' @ntm_launch running; eval 'cd '\''<dir>'\'' && <agent command>'; '/usr/bin/tmux' set-option -p -t '%5' @ntm_launch exited
```

| State | Meaning |
|---|---|
| `unknown` | Spawn sets this before typing. It stays while the shell is still starting, or if tmux can't answer. |
| `running` | The shell began the line and it has not returned. |
| `exited` | The line returned with any exit code, or the pane closed or is dead. |

Why: it does not depend on the agent's name, so antigravity, opencode, plugins,
`systemd-run` and environment prefixes all work; it cannot miss a fast exit; and a slow
shell reads `unknown`, never `exited`. No exit code is recorded, because `$?` is a syntax
error in fish, and an agent that exits with 0 is still not running. `PaneAgentProcess`
and `HasChildAlive` are not used.

"Started" is not "healthy", so spawn also requires `running` to hold for 2 seconds
before it types.

The tracked line is only typed. The manifest, which the session monitor relaunches from,
keeps the plain command.

**An exit, once seen, stays.** All of spawn reads the state through one closure,
`launchState(paneID)`. When it sees `exited`, it remembers that pane and answers `exited`
from then on. Without this, an agent that exited, was denied its prompts, and was then
relaunched from shell history would be reported as `running`, although it was given nothing.

**The report belongs to one launch.** `ntm respawn` and the session monitor relaunch agents
without the tracked line, so a pane in a reused session can hold an old `exited` for a
healthy agent. So `hasExited`, which the assign phase asks, answers only for panes that
this spawn launched. `resume --spawn` refuses an existing session, so all its panes are new.

Checked during implementation: `spawnWithHandoff` is the only caller of this path, and it
returns an error if the session exists (`internal/cli/resume.go:337`) before it calls
`spawnSessionLogic` (`:353`). So every agent pane it then reads was launched, with the tracked
line, by that same command, and no older `exited` can be there. The direct
`tmux.GetLaunchState` call at `:374` needs no filter. `resume --inject`, which does use existing
sessions, does not read the launch state. Confirmed by running `resume --spawn` against a live
session on a private server: it refused, exit code 1, and the panes were unchanged.

### 2. Still unknown at the deadline
Send the prompts anyway and report `unknown`; the exit code stays 0. This keeps #158. The
state is read again before each prompt, during the idle wait, before each init prompt and
piece of work, and at the end, so a late answer is used. The 30-second idle wait for the user
prompt is unchanged, except that an exit ends it.

### 3. Time limits
| Case | Delay before the first prompt |
|---|---|
| Agent exits during the first wait or the idle wait | None is sent. The pane is finished within about 0.3 s of the exit. |
| Agent exits during a stagger | None is sent. The pane is held until its stagger delay ends. |
| Healthy agent | 2 s after the shell reaches the launch line (was 150 ms after typing). |
| Slow shell | The shell's own delay plus 2 s, at most about 32 s. |
| Never reports | 30 s, then the prompts are sent. |

Panes wait in parallel, so these are per spawn, not per agent. **Every spawn, even one with
no prompts, now takes at least about 2 s longer**, because it needs the answer to
report it. 30 s is the same as the existing idle wait, and is above the 17.7 s measured for a
slow shell; only a pane that never reports waits that long. 2 s is over ten times the
slowest rejection measured.

### 4. Reporting
| Where | Agent exited | Script-visible change |
|---|---|---|
| Exit code | 1 if **any** agent exited, after all other work is done | **Yes** (was 0) |
| JSON | Full response as before, one document; `panes[].status` is `running`, `exited` or `unknown` | **Yes**: new field. `created` stays true, because the session exists |
| Text | Warning when known, and the error on stderr at the end, naming type and pane | Yes |
| "All staggered prompts delivered" | Printed only if they all were | Yes |
| "sending prompt anyway" | Not printed for an exited agent | Yes |
| Post-spawn hooks | Still run (text mode only, as today), with `NTM_SPAWN_SUCCESS=false` | **Yes** |
| Audit | `success: false`, the error, and a new `agents_exited` count | Yes |
| Webhook | `agent.error` instead of `agent.started`; no `agent_spawn` analytics event | **Yes** |
| OpenAI successes in `.ntm/rate_limits.json` | Recorded once, after setup, for the Codex agents that did not exit. The file is read again first, so limits recorded meanwhile are kept. If it can't be read, spawn warns and leaves it alone | Yes: fewer successes are counted, and a broken file is no longer replaced |
| `--assign` | Exited panes are not waited for and get no init prompt or work. This is asked again right before each one is sent. If no agent is left, the ready wait ends at once | Yes |
| Stagger state | The prompt stays `sent: false`; the batch is still marked complete | Dashboard only |

An `unknown` agent is reported as before apart from its status and a text-mode warning.
Exit code 1 for a partial failure follows `--robot-restart-pane`, which reports failure if
any pane failed.

The launches are checked twice: after setup, and again after the assign phase. Webhooks,
analytics, the OpenAI count, hooks and Agent Mail registration use the first check, because
they run before the assign phase. So an agent that exits during the assign phase shows only
in its status, the exit code, the error and the audit count.

The error reads "exited during launch", not "agent exited during launch". The robot pattern
library (`internal/robot/patterns.go:158`) takes `agent exited` on any agent's screen as that
agent's own error, and an agent that runs `ntm spawn` shows this text on its screen.

### 5. Scope
| Path | Decision |
|---|---|
| `ntm spawn`, with and without `--assign` | In. |
| `resume --spawn` | In, small. It calls the same function, which now returns an error for a partial failure. Without a matching edit the healthy agents would lose their handoff. |
| `ntm add` | Separate issue (bd-ku9ur). It launches agents one after another in a loop, so the same wait would add 2 s per agent; it needs its loop split first. `TrackLaunch` and `waitForAgentLaunch` can be reused. |
| `--robot-spawn` | Separate issue (bd-m4rog). Another package and launch function, its own `ready` field and response contract, and it types only with `--spawn-assign-work`. `TrackLaunch` and `GetLaunchState` are in `internal/tmux`, so it can use them. |
| Resilience monitor guard, context rotation | Out, per the brief. |

## Desired End State
### Observable Behaviors
1. Given an agent that exits before, just after, or some time after the first check, when
   spawn runs, then nothing further is typed into its pane and it is reported `exited`, even if
   something relaunches it before spawn ends.
2. Given a healthy agent, a slow agent, or a slow shell, then every prompt arrives and it is
   reported `running`.
3. Given a shell that never reports, then the prompts are still sent and it is reported `unknown`.
4. Given several agents and one failure, then only that one is withheld and named; exit code 1.
5. Given `--assign`, then an agent that exits at any point up to the last send is skipped, the
   others are served, and a healthy agent with an old exit report is not skipped.
6. Given `resume --spawn`, then exited panes are skipped and others get the handoff.
7. Given a rate limit recorded while spawn waits, then it is still there afterwards.

## What We're NOT Doing
- No change to `ntm add`, `--robot-spawn`, restart paths, the monitor or context rotation.
- No new files, flags, config keys or compatibility switches. No redesign of spawn.
- No exit code or error text capture from the agent; the pane shows it.

### Known limits
- **Text already typed can still reach the shell.** If an agent stays up for over 2 s without
  reading its input and then exits, the terminal hands the unread text to the shell. The
  same applies if it exits in the 1.5 s between the text and the second Enter. Both were
  true before, for a much wider range of cases.
- If an agent dies from Ctrl-C, the shell drops the rest of the line, so it reads `running`.
- If a person stops an agent with Ctrl-Z while spawn runs, the shell moves on to the second
  report, so it reads `exited`.
- A template that ends in `&` runs the agent in the background, so it reads `exited` at once.
- An agent that exited and was relaunched before spawn ended is reported `exited` and gets no
  prompts from spawn. That is on purpose: spawn withheld them.
- The session monitor keeps its own copy of the rate limits in memory and may later write it
  over the success count that spawn recorded. That was already so.
- The launch line in the pane and in shell history is longer, and quotes in it show as `'\''`.
- The new error text avoids one robot pattern, but a failed spawn still prints `Error: ...`,
  which another pattern (`patterns.go:150`) matches, as every failed ntm command does. This
  was read, not run.

## Testing Strategy
- **Framework**: Go `testing`, `testing/synctest` for a fake clock (standard library, Go 1.26),
  `pgregory.net/rapid` (already used).
- **Closure**: the real CLI in a helper process, with stand-in agents on a private tmux server.
- **Integration**: a real shell and tmux for the launch line. **Unit**: the wait rules and the
  rate-limit file.
- Nothing in the span is mocked. Agent Mail is the existing fake HTTP server, and `cass`, `br`
  and `bv` are short scripts, because all are outside the system.

### Test count: 18 new tests, and why that is enough
Twelve tests drive the real spawn path (11 through the CLI, one through `spawnSessionLogic`),
three cover the wait rules with a fake clock, one covers the rate-limit file, and two
cover the launch line in a real shell. Each row below is one way the change could be
wrong, and 24 deliberate breakages of the new code were each caught (see "Evidence").

| # | Test | What only it covers |
|---|---|---|
| 1 | `TestTrackLaunch_ReportsState` (10 cases) | how a line can end; stale state; trailing `;`, `#`, `&`; closed pane |
| 2 | `TestTrackLaunch_TmuxErrors` | tmux cannot answer: `unknown`, not `exited` |
| 3 | `TestWaitForAgentLaunch` (9 cases) | exact timing |
| 4 | `TestWaitForAgentLaunch_Properties` | any order of states |
| 5 | `TestWaitForPaneAgentIdle_EndsWhenAgentExits` | an exit ends the 30 s idle wait at once |
| 6 | `TestRecordCodexSuccesses` | recorded limits kept; unreadable file left alone; nothing to record |
| 7 | `TestClosure_SpawnWithholdsPromptsFromExitedAgent` | four agents, one fails; JSON; exit code; plain command in the manifest |
| 8 | `TestClosure_SpawnSlowShellIsNotAFailure` | slow shell; success exits 0 |
| 9 | `TestClosure_SpawnUnknownLaunchStillGetsPrompts` | #158 at the deadline |
| 10 | `TestClosure_SpawnWithholdsEveryPromptKind` | bootstrap, CASS, recovery; exit during the 2 s |
| 11 | `TestClosure_SpawnAgentExitsDuringStaggeredWait` | text mode, hook, stagger state; a limit recorded while spawn waits |
| 12 | `TestClosure_SpawnRelaunchedAgentStaysExited` | an exit stays, whether first seen by the first wait or by a later check |
| 13 | `TestClosure_SpawnAgentExitsDuringIdleWait` | no prompt, and no "sending prompt anyway" |
| 14 | `TestClosure_SpawnAssignSkipsExitedAgent` | `--assign`, one and all agents gone |
| 15 | `TestClosure_SpawnAssignLateExits` | exit in the ready wait, while init prompts are sent, and while work is sent |
| 16 | `TestClosure_SpawnAssignIgnoresEarlierSpawnsExits` | an old report in a reused session |
| 17 | `TestClosure_ResumeSpawnSkipsExitedAgent` | handoff, in text and with `--json` |
| 18 | `TestSpawnSessionLogic_ExitedAgentEvents` | webhooks and the OpenAI success count |

**Breadth**

| Dimension | Values (test) |
|---|---|
| Prompt kind | bootstrap (7, 10), CASS (10), recovery (10), user (7, 13), staggered user (11, 12), init (14-16), work (15), handoff (17) |
| Result state | running (7, 8, 15), exited (7, 10-18), unknown (9) |
| Output | JSON (7-10, 14-17), text (11-13, 17) |
| Agent type | claude, codex, antigravity, opencode (7, 15). The last two are unknown to `PaneAgentProcess` |
| Side effect | exit code (7-17), hook, stagger state (11), webhook (18), rate limit (6, 11, 18), manifest (7) |

**Depth**

| Situation | Test |
|---|---|
| Slow agent / slow shell | 7 / 8, 3 |
| Exit before the first check / just after it / at 1.9 s | 3, 7 / 3 / 3, 10 |
| Exit during a stagger / the idle wait / the ready wait / init sends / work sends | 11 / 5, 13 / 15 / 15 / 15 |
| Exit, then relaunched before spawn ends | 12 |
| Exit report left by an earlier launch | 1, 16 |
| tmux errors, lasting and brief | 2 / 3 |
| Several panes, one failing / every agent failing | 7 / 14 |

Not covered by a new test: the audit fields and the skipped `agent_spawn` analytics event
(each one line beside tested code), the second launch check in **text** mode with `--assign`
(the JSON path is tested), and Gemini's `/model` step, which comes after the same early return
as test 10.

## Workflow Closure
### Production Operation Chain
`ntm spawn -> TrackLaunch + SendKeys -> pane shell runs the line -> @ntm_launch -> launchState / waitForAgentLaunch (goroutine) -> sendPrompt -> agent input / shell -> checkLaunches -> waitForAgentsReady -> sendInitPromptToReadyAgents -> runAssignmentPhase (each asks hasExited) -> agent input / shell -> checkLaunches -> SpawnResponse, exit code`

The three assign steps run only with `--assign`.

### Closure Test: "an agent that exits is typed nothing more and is reported; the others get their prompts" [BLOCKING: async edges and a process boundary]
- **SOURCE (seed only)**: `config.toml` agent commands, project folder, fake Agent Mail, saved checkpoint, handoff file, stand-in `br` output.
- **TRIGGER (start)**: the CLI through `Execute` (`internal/cli/root.go:2465`), into `spawnSessionLogic` (`internal/cli/spawn.go:1552`) (boundary = outermost).
- **DRIVERS (async edges)**: prompt goroutines -> `waitForSpawnSetupCompletion` (`spawn.go:3019`), which the CLI runs before it returns; the assign phase runs in the same call. No test sleeps for a fixed time to let spawn catch up. Test 12 waits for spawn's own output before it relaunches the agents.
- **OBSERVE (assert via)**: spawn's stdout, stderr and exit code; what each agent read from its terminal; `capture-pane` for the dead pane; the files spawn saves.
- **FORBIDDEN SPAN**: `TrackLaunch`, `GetLaunchState`, `waitForAgentLaunch`, `launchState`, `sendPrompt`, `checkLaunches`, `hasExited`, `recordCodexSuccesses`, `@ntm_launch`. Tests 7-18 call or set none of these. Test 7 only checks that the option's name is absent from the manifest.
- **RED-AT-SEAM proof**: see "Evidence", which names the failing test for each part removed.
- **DRIVABILITY**: stores are injected through environment and config. The clock is real in closure tests, with waits of seconds; the timing rules themselves run on a fake clock in tests 3 to 5.
- **EXECUTION (must run)**: tmux, `/bin/sh` and, for test 12, `bash`. The tests fail if one is missing; they do not skip.

Behavior 1 below is LEAF support for this promise, as are the wait rules in Behavior 2.

## Before starting
Run every test command below with this environment, so that no live session, Agent Mail
server, `cass` process or user config is touched:

```bash
cd /home/maceo/Dev/ntm
export PATH=/usr/local/go/bin:/usr/bin:/bin     # leaves out cass and cm
export GOCACHE=$(go env GOCACHE) GOMODCACHE=$(go env GOMODCACHE)   # before HOME changes
export TMUX_TMPDIR=$(mktemp -d /mnt/agent-tmp/ntm405.XXXX)
export TMPDIR=$TMUX_TMPDIR HOME=$TMUX_TMPDIR/home AGENT_MAIL_URL=http://127.0.0.1:9/mcp/
export XDG_CONFIG_HOME=$HOME/.config XDG_DATA_HOME=$HOME/.local/share
mkdir -p "$XDG_CONFIG_HOME"
unset TMUX TMUX_PANE AGENT_NAME NTM_CONFIG NTM_PROJECTS_BASE
```

Work in this order. Each step leaves a package that builds, except where a red step says otherwise.
1. Behavior 0: the existing test stand-ins. They pass on the current code too.
2. The closure tests of Behavior 2. See all 12 fail (outer loop); they also cover 3 and 4.
3. Behavior 1, red then green.
4. The unit tests of Behavior 2, red. Then the edits of Behaviors 2 **and** 3 together,
   because the `spawn.go` diff uses the new `SkipPane` field.
5. Behavior 4, whose `errAgentExited` comes from step 4.

---

## Behavior 0: existing tests use stand-in agents that stay up

`ntm spawn` now fails for an agent that exits at once, and some existing opt-in tests use one
as a stand-in, or need a real `claude`. Without these edits, `TestCLISpawnSendAndStatus`,
`TestCLIAddCommand`, `TestCLIKillCommand` and `TestRESTPaneOutput` pass today and fail after the
change, on a machine without Claude. They do not run in a default `go test ./...`.

**Files touched**: `tests/integration/cli_tmux_test.go`, `tests/integration/rest_integration_test.go`,
`tests/testutil/session.go`, `tests/e2e/ollama_test.go`. `CreateNTMConfig` has no other caller today.

```diff
--- a/tests/integration/cli_tmux_test.go
+++ b/tests/integration/cli_tmux_test.go
@@ -24,15 +24,15 @@
 
 	logger := testutil.NewTestLogger(t, t.TempDir())
 
-	// Use a temp config that stubs agent binaries to /bin/true to avoid external dependencies.
+	// Use a temp config that stubs agent binaries to /bin/cat, which stays up, to avoid external dependencies.
 	projectsBase := t.TempDir()
 	configPath := filepath.Join(t.TempDir(), "config.toml")
 	configContents := fmt.Sprintf(`projects_base = "%s"
 
 [agents]
-claude = "/bin/true"
-codex = "/bin/true"
-gemini = "/bin/true"
+claude = "/bin/cat"
+codex = "/bin/cat"
+gemini = "/bin/cat"
 `, projectsBase)
 	if err := os.WriteFile(configPath, []byte(configContents), 0644); err != nil {
 		t.Fatalf("failed to write temp config: %v", err)
@@ -111,9 +111,9 @@
 	configContents := fmt.Sprintf(`projects_base = "%s"
 
 [agents]
-claude = "/bin/true"
-codex = "/bin/true"
-gemini = "/bin/true"
+claude = "/bin/cat"
+codex = "/bin/cat"
+gemini = "/bin/cat"
 `, projectsBase)
 	if err := os.WriteFile(configPath, []byte(configContents), 0644); err != nil {
 		t.Fatalf("failed to write temp config: %v", err)
@@ -175,9 +175,9 @@
 	configContents := fmt.Sprintf(`projects_base = "%s"
 
 [agents]
-claude = "/bin/true"
-codex = "/bin/true"
-gemini = "/bin/true"
+claude = "/bin/cat"
+codex = "/bin/cat"
+gemini = "/bin/cat"
 `, projectsBase)
 	if err := os.WriteFile(configPath, []byte(configContents), 0644); err != nil {
 		t.Fatalf("failed to write temp config: %v", err)
```
```diff
--- a/tests/integration/rest_integration_test.go
+++ b/tests/integration/rest_integration_test.go
@@ -347,8 +347,9 @@
 	// Create a live tmux session first
 	projectsBase := t.TempDir()
 	session := testutil.CreateTestSession(t, logger, testutil.SessionConfig{
-		Agents:  testutil.AgentConfig{Claude: 1},
-		WorkDir: projectsBase,
+		Agents:    testutil.AgentConfig{Claude: 1},
+		WorkDir:   projectsBase,
+		ExtraArgs: []string{"--config", testutil.CreateNTMConfig(t, filepath.Join(projectsBase, "session"), logger)},
 	})
 	logger.Log("Created tmux session: %s", session)
 
@@ -389,8 +390,9 @@
 	// Create session with one Claude agent
 	projectsBase := t.TempDir()
 	session := testutil.CreateTestSession(t, logger, testutil.SessionConfig{
-		Agents:  testutil.AgentConfig{Claude: 1},
-		WorkDir: projectsBase,
+		Agents:    testutil.AgentConfig{Claude: 1},
+		WorkDir:   projectsBase,
+		ExtraArgs: []string{"--config", testutil.CreateNTMConfig(t, filepath.Join(projectsBase, "session"), logger)},
 	})
 
 	// Send a marker to the user pane
@@ -866,8 +868,9 @@
 	// Step 1: Create session using CLI (REST spawn not yet available)
 	projectsBase := t.TempDir()
 	session := testutil.CreateTestSession(t, logger, testutil.SessionConfig{
-		Agents:  testutil.AgentConfig{Claude: 1},
-		WorkDir: projectsBase,
+		Agents:    testutil.AgentConfig{Claude: 1},
+		WorkDir:   projectsBase,
+		ExtraArgs: []string{"--config", testutil.CreateNTMConfig(t, filepath.Join(projectsBase, "session"), logger)},
 	})
 	logger.Log("Step 1: Session created: %s", session)
 
```
```diff
--- a/tests/testutil/session.go
+++ b/tests/testutil/session.go
@@ -246,15 +246,16 @@
 }
 
 // CreateNTMConfig creates a temporary NTM config file pointing to the given project directory.
+// Its agents are cat: ntm spawn fails for an agent that exits at once.
 func CreateNTMConfig(t *testing.T, projectDir string, logger *TestLogger) string {
 	t.Helper()
 	configContent := fmt.Sprintf(`
 projects_base = %q
 
 [agents]
-claude = "echo claude"
-codex = "echo codex"
-gemini = "echo gemini"
+claude = "cat"
+codex = "cat"
+gemini = "cat"
 `, filepath.Dir(projectDir))
 
 	configPath := filepath.Join(t.TempDir(), "config.toml")
```
```diff
--- a/tests/e2e/ollama_test.go
+++ b/tests/e2e/ollama_test.go
@@ -206,7 +206,7 @@
 	config := fmt.Sprintf(`projects_base = %q
 
 [agents]
-ollama = "sh -lc 'echo local-ollama-ready {{shellQuote (.Model | default \"codellama:latest\")}}; sleep 2'"
+ollama = "sh -lc 'echo local-ollama-ready {{shellQuote (.Model | default \"codellama:latest\")}}; sleep 300'"
 claude = "echo claude"
 codex = "echo codex"
 gemini = "echo gemini"
```

Run, before and after the rest of this plan:

```bash
NTM_INTEGRATION_TESTS=1 NTM_DISABLE_INTERNAL_MONITOR=1 SHELL=/bin/sh go test ./tests/integration -count=1 -timeout 15m \
  -run 'TestCLISpawnSendAndStatus|TestCLIAddCommand|TestCLIKillCommand|TestREST(SessionsWithLiveTmux|PaneOutput|FullSessionFlow)|TestConfig'
```

Expected both times: all pass except `TestRESTSessionsWithLiveTmux` and `TestRESTFullSessionFlow`,
which already fail today because the REST list of sessions is empty
(`expected array for key sessions, got <nil>`).

### Success Criteria
- [x] The same results before and after. `NTM_DISABLE_INTERNAL_MONITOR` is only for this command: the closure tests set it themselves.

---

## Behavior 1: the shell reports how a launch went

### Test Specification
**Given** a pane at a shell, with a report left from an earlier launch
**When** the tracked line is typed
**Then** the state is `unknown` before, `running` while the command is up, and `exited` once it returns or the pane closes.

**Edge Cases**: command not found, missing folder, clean exit, environment prefix, trailing `;`, `#` comment and `&`, `exec`, no tmux server.
**Property**: none. The inputs are shell syntax, not a generated domain; the ten cases are the ways a line can end.
**Files touched**: `internal/tmux/session.go`, `internal/tmux/session_test.go`.

#### 🔴 Red: append to `internal/tmux/session_test.go` (after its last line)
```go
// bd-405pc: a real shell reports how a tracked launch went.
func TestTrackLaunch_ReportsState(t *testing.T) {
	skipIfNoTmux(t)
	socketDir, err := os.MkdirTemp("/tmp", "ntmtx")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX_TMPDIR", socketDir)
	t.Setenv("TMUX", "")
	if _, err := DefaultClient.Run("new-session", "-d", "-s", "launch", "-x", "200", "-y", "50", "/bin/sh"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = DefaultClient.Run("kill-server")
		_ = os.RemoveAll(socketDir)
	})

	tests := []struct {
		name, command string
		want          LaunchState
	}{
		{"stays up", "cd /tmp && cat", LaunchRunning},
		{"exits with an error", "cd /tmp && sh -c 'exit 2'", LaunchExited},
		{"exits cleanly", "cd /tmp && true", LaunchExited},
		{"command not found", "cd /tmp && no-such-agent-405pc", LaunchExited},
		{"folder is missing", "cd /no-such-folder-405pc && cat", LaunchExited},
		{"environment and wrapper", "cd /tmp && A='b c' env sh -c 'exit 1'", LaunchExited},
		{"trailing semicolon", "cd /tmp && true; ", LaunchExited},
		{"trailing comment", "cd /tmp && true # note", LaunchExited},
		{"trailing ampersand", "cd /tmp && true &", LaunchExited},
		{"exec closes the pane", "cd /tmp && exec true", LaunchExited},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pane, err := DefaultClient.Run("split-window", "-d", "-t", "launch", "-P", "-F", "#{pane_id}", "/bin/sh")
			if err != nil {
				t.Fatal(err)
			}
			pane = strings.TrimSpace(pane)
			t.Cleanup(func() { _ = KillPane(pane) })
			// What an earlier launch reported must not be read as this one's.
			if _, err := DefaultClient.Run("set-option", "-p", "-t", pane, "@ntm_launch", "exited"); err != nil {
				t.Fatal(err)
			}
			line, err := TrackLaunch(pane, tt.command)
			if err != nil {
				t.Fatal(err)
			}
			if got := GetLaunchState(pane); got != LaunchUnknown {
				t.Fatalf("state before the launch = %s, want unknown", got)
			}
			if err := SendKeys(pane, line, true); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for GetLaunchState(pane) != tt.want && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if got := GetLaunchState(pane); got != tt.want {
				t.Fatalf("state = %s, want %s", got, tt.want)
			}
		})
	}
}

// bd-405pc: when tmux can't answer, the state is unknown, not exited.
func TestTrackLaunch_TmuxErrors(t *testing.T) {
	skipIfNoTmux(t)
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	if got := GetLaunchState("%1"); got != LaunchUnknown {
		t.Errorf("state with no server = %s, want unknown", got)
	}
	if line, err := TrackLaunch("%1", "cat"); err == nil {
		t.Errorf("TrackLaunch with no server = %q, want an error", line)
	}
}
```

Run `go test ./internal/tmux -run 'TestTrackLaunch' -count=1`.
Expected failure: the package does not build, `undefined: TrackLaunch`. That is the right
reason: the function is new.

#### 🟢 Green: `internal/tmux/session.go`, inserted before line 1368
```diff
--- a/internal/tmux/session.go
+++ b/internal/tmux/session.go
@@ -1365,6 +1365,58 @@
 	return fmt.Sprintf("cd %s && %s", ShellQuote(projectDir), safeCommand), nil
 }
 
+// LaunchState is what a pane's shell has reported about the command line built
+// by TrackLaunch.
+type LaunchState string
+
+const (
+	LaunchUnknown LaunchState = "unknown" // the shell hasn't reached the command, or tmux can't say
+	LaunchRunning LaunchState = "running" // the command started and hasn't returned
+	LaunchExited  LaunchState = "exited"  // the command returned, or the pane has closed
+)
+
+// TrackLaunch returns cmd as a command line that records in the pane's
+// @ntm_launch option when it starts and when it returns, and clears what an
+// earlier launch left there. The shell itself reports, so this holds for any
+// agent or wrapper, and for one that exits too fast to be seen running.
+//
+// The option describes only the launch it was made for. Commands that relaunch
+// an agent another way, such as ntm respawn and the session monitor, don't
+// update it, so a later reader can find an old "exited" on a healthy pane.
+func TrackLaunch(paneID, cmd string) (string, error) {
+	if err := DefaultClient.RunSilent("set-option", "-p", "-t", paneID, "@ntm_launch", string(LaunchUnknown)); err != nil {
+		return "", err
+	}
+	tmuxPath := "tmux"
+	if DefaultClient.Remote == "" {
+		tmuxPath = ShellQuote(BinaryPath())
+	}
+	report := func(state LaunchState) string {
+		return fmt.Sprintf("%s set-option -p -t %s @ntm_launch %s", tmuxPath, ShellQuote(paneID), state)
+	}
+	// eval keeps a ";", "&" or "#" at the end of cmd from breaking or hiding
+	// the second report.
+	return report(LaunchRunning) + "; eval " + ShellQuote(cmd) + "; " + report(LaunchExited), nil
+}
+
+// GetLaunchState reads what TrackLaunch's command line last reported.
+func GetLaunchState(paneID string) LaunchState {
+	// For a pane that has closed, tmux succeeds and prints empty fields.
+	out, err := DefaultClient.Run("display-message", "-p", "-t", paneID, "#{pane_id} #{pane_dead} #{@ntm_launch}")
+	if err != nil {
+		return LaunchUnknown
+	}
+	fields := strings.Fields(out)
+	switch {
+	case len(fields) == 0, fields[0] != paneID, len(fields) > 1 && fields[1] == "1":
+		return LaunchExited
+	case len(fields) == 3 && (fields[2] == string(LaunchRunning) || fields[2] == string(LaunchExited)):
+		return LaunchState(fields[2])
+	default:
+		return LaunchUnknown
+	}
+}
+
 // AttachOrSwitch attaches to a session or switches if already in tmux
 func (c *Client) AttachOrSwitch(session string) error {
 	if c.Remote == "" {
```

Run the same command; expect both tests to pass.

#### 🔵 Refactor
- [x] `report` is the only place that builds the option command. No other wrapper is added.
- [x] Package functions only; no `Client` methods, since nothing needs a second client.

### Success Criteria
- [x] Red, then green, with the command above.

---

## Behavior 2: spawn withholds prompts from an exited agent and reports it

### Test Specification
**Given** stand-in agents of which some exit and some stay up
**When** `ntm spawn` runs
**Then** the ones that stay up receive every prompt, the exited panes receive none after the exit, and the output, exit code, hook, events and stagger state say which is which.

**Edge Cases**: the breadth and depth tables above.
**Property** (Invariant): for any sequence of reported states, the wait ends within 32.2 s,
returns the last state it saw, and returns `running` only after 2 s of running.
**Domain**: sequences of 1 to 40 states, each a 100 ms poll, weighted away from `exited`.
**Files touched**: `internal/cli/spawn.go`, `internal/output/schema.go`, `internal/cli/spawn_test.go`.

#### 🔴 Red
In `internal/cli/spawn_test.go`, add these imports: `errors`, `maps`, `testing/synctest`,
`github.com/Dicklesworthstone/ntm/internal/checkpoint`, `.../internal/events` and
`.../internal/ratelimit` (leave out `testing/synctest` until the unit tests are added). Append
the closure tests:

```go
// Stand-in agents for the launch tests. Each is a shell script that spawn runs
// by absolute path, so a login shell that resets PATH can't pick a real agent.
// The ones that stay up show an idle-looking prompt, and append every line
// typed to them to received.log.
const (
	standInStaysUp = "printf '> '\n" +
		"while IFS= read -r line; do printf '%s\\n' \"$line\" >> \"$0.received.log\"; printf '> '; done\n"
	standInStartsSlow = "sleep 4\n" + standInStaysUp
	standInExits      = "echo \"error: unexpected argument\" >&2\nexit 2\n"
)

// launchEnv is a closureEnv with its own tmux server and stand-in agents.
type launchEnv struct {
	*closureEnv
	mail *fakeAgentMail
	root string
}

// newLaunchEnv writes a config whose [agents] entries (config key to script
// body) are stand-ins. extra is added to the end of the config.
func newLaunchEnv(t *testing.T, agents map[string]string, extra string) *launchEnv {
	t.Helper()
	e := &launchEnv{closureEnv: newClosureEnv(t), mail: newFakeAgentMail(t)}
	e.root = filepath.Dir(e.workDir)
	e.useAgentMail(e.mail)
	e.set("SHELL", "/bin/sh")
	e.set("NTM_DISABLE_INTERNAL_MONITOR", "") // it would also turn off the manifest
	e.privateTmux(t)
	var commands strings.Builder
	for name, body := range agents {
		writeFile(t, e.script(name), "#!/bin/sh\n"+body)
		if err := os.Chmod(e.script(name), 0o755); err != nil {
			t.Fatal(err)
		}
		// The template names the model because some agent types always pass one.
		fmt.Fprintf(&commands, "%s = %q\n", name, e.script(name)+" {{shellQuote .Model}}")
	}
	e.writeConfig(t, fmt.Sprintf("projects_base = %q\n\n[agents]\n%s\n[spawn_pacing.headroom]\nenabled = false\n\n[integrations.dcg]\nenabled = false\n\n[integrations.rch]\nenabled = false\n%s",
		e.projectsBase(), commands.String(), extra))
	return e
}

// project makes a session's folder, so spawn doesn't ask to create it.
func (e *launchEnv) project(t *testing.T, session string) string {
	t.Helper()
	dir := e.projectDir(session)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (e *launchEnv) script(name string) string { return filepath.Join(e.root, "stand-in-"+name+".sh") }

func (e *launchEnv) receivedLog(name string) string { return e.script(name) + ".received.log" }

// received is everything typed to a stand-in that stayed up.
func (e *launchEnv) received(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(e.receivedLog(name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// tmux runs a command on the environment's private server.
func (e *launchEnv) tmux(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("tmux", args...)
	cmd.Env = append(os.Environ(), "TMUX=", "TMUX_TMPDIR="+e.vars["TMUX_TMPDIR"])
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// pane is the id of the session's first pane of a type.
func (e *launchEnv) pane(t *testing.T, session, paneType string) string {
	t.Helper()
	for _, line := range strings.Split(e.tmux(t, "list-panes", "-s", "-t", session, "-F", "#{pane_id} #{@ntm_type}"), "\n") {
		if id, typ, _ := strings.Cut(line, " "); typ == paneType {
			return id
		}
	}
	t.Fatalf("no %s pane in %s", paneType, session)
	return ""
}

// screen is a pane's whole history, with wrapped lines joined. For a pane left
// at a shell, it shows anything that was typed there.
func (e *launchEnv) screen(t *testing.T, session, paneType string) string {
	t.Helper()
	return e.tmux(t, "capture-pane", "-p", "-J", "-S", "-", "-t", e.pane(t, session, paneType))
}

// waitForText waits until a file has text in it.
func waitForText(t *testing.T, path, text string) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		data, _ := os.ReadFile(path)
		if strings.Contains(string(data), text) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never had %q:\n%s", path, text, data)
		}
	}
}

// spawnOutput is what the launch tests read from spawn's JSON. With --assign,
// the usual response is under "spawn".
type spawnOutput struct {
	Created bool `json:"created"`
	Panes   []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	} `json:"panes"`
	Spawn *spawnOutput `json:"spawn"`
	Init  struct {
		AgentsReached int `json:"agents_reached"`
	} `json:"init"`
	Assign struct {
		Assignments []struct {
			AgentType  string `json:"agent_type"`
			PromptSent bool   `json:"prompt_sent"`
		} `json:"assignments"`
	} `json:"assign"`
}

func parseSpawnOutput(t *testing.T, out string) spawnOutput {
	t.Helper()
	var response spawnOutput
	decoder := json.NewDecoder(strings.NewReader(out))
	if err := decoder.Decode(&response); err != nil || decoder.More() {
		t.Fatalf("stdout isn't one JSON object (%v): %q", err, out)
	}
	if response.Spawn != nil {
		response.Created, response.Panes = response.Spawn.Created, response.Spawn.Panes
	}
	if !response.Created {
		t.Errorf("created = false, but the session exists")
	}
	return response
}

// paneStatuses maps each pane type in spawn's JSON to its status.
func paneStatuses(t *testing.T, out string) map[string]string {
	t.Helper()
	statuses := map[string]string{}
	for _, pane := range parseSpawnOutput(t, out).Panes {
		statuses[pane.Type] = pane.Status
	}
	return statuses
}

func mustContain(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("%s lacks %q:\n%s", what, want, got)
		}
	}
}

func mustNotContain(t *testing.T, what, got string, unwanted ...string) {
	t.Helper()
	for _, text := range unwanted {
		if strings.Contains(got, text) {
			t.Errorf("%s has %q:\n%s", what, text, got)
		}
	}
}

// bd-405pc: four agents, of which only Codex exits. It gets no prompt and is
// reported; the others, one slow and one of a type PaneAgentProcess doesn't
// know, get both of theirs.
func TestClosure_SpawnWithholdsPromptsFromExitedAgent(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{
		"claude": standInStaysUp, "codex": standInExits, "antigravity": standInStartsSlow, "oc": standInStaysUp,
	}, "")
	env.project(t, "mixed")

	run := env.runHelper("execute", "", "spawn", "mixed", "--cc=1", "--cod=1", "--agy=1", "--oc=1",
		"--no-cass-context", "--no-recovery", "--prompt=PROMPT-MARK", "--json")

	want := map[string]string{"user": "", "claude": "running", "codex": "exited", "agy": "running", "oc": "running"}
	if got := paneStatuses(t, run.stdout); !maps.Equal(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
	if run.code != 1 {
		t.Errorf("exit code = %d, want 1", run.code)
	}
	screen := env.screen(t, "mixed", "cod")
	mustContain(t, "exited pane", screen, "error: unexpected argument")
	mustNotContain(t, "exited pane", screen, "register with agent mail", "PROMPT-MARK")
	for _, name := range []string{"claude", "antigravity", "oc"} {
		mustContain(t, name+" input", env.received(t, name), "register with agent mail", "PROMPT-MARK")
	}
	// The session monitor relaunches from the manifest, so that keeps the
	// agent's own command, without the launch report.
	manifest := string(mustReadFile(t, filepath.Join(env.vars["XDG_DATA_HOME"], "ntm", "manifests", "mixed.json")))
	mustContain(t, "manifest", manifest, env.script("claude"), env.script("codex"))
	mustNotContain(t, "manifest", manifest, "@ntm_launch", "eval ")
}

// bd-405pc: a shell that takes a while to reach the launch command isn't a
// failed agent, and a spawn whose agents all start succeeds.
func TestClosure_SpawnSlowShellIsNotAFailure(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{"claude": standInStaysUp}, "")
	slowShell := filepath.Join(env.root, "slow-shell")
	writeFile(t, slowShell, "#!/bin/sh\nsleep 4\nexec /bin/sh -i\n")
	if err := os.Chmod(slowShell, 0o755); err != nil {
		t.Fatal(err)
	}
	env.set("SHELL", slowShell)
	env.project(t, "slowshell")

	run := env.runHelper("execute", "", "spawn", "slowshell", "--cc=1",
		"--no-cass-context", "--no-recovery", "--prompt=PROMPT-MARK", "--json")

	if run.err != nil {
		t.Errorf("spawn failed: %v", run.err)
	}
	if got := paneStatuses(t, run.stdout)["claude"]; got != "running" {
		t.Errorf("status = %q, want running", got)
	}
	mustContain(t, "claude input", env.received(t, "claude"), "register with agent mail", "PROMPT-MARK")
}

// bd-405pc: when the shell never reports the launch, spawn can't tell what
// happened, so it still sends the prompts (#158) and says it doesn't know.
func TestClosure_SpawnUnknownLaunchStillGetsPrompts(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{"claude": standInStaysUp}, "")
	// The pane's "shell" only records what is typed, so nothing is launched.
	env.set("SHELL", env.script("claude"))
	env.project(t, "unknown")

	run := env.runHelper("execute", "", "spawn", "unknown", "--cc=1",
		"--no-cass-context", "--no-recovery", "--prompt=PROMPT-MARK", "--json")

	if run.err != nil {
		t.Errorf("spawn failed: %v", run.err)
	}
	if got := paneStatuses(t, run.stdout)["claude"]; got != "unknown" {
		t.Errorf("status = %q, want unknown", got)
	}
	mustContain(t, "pane input", env.received(t, "claude"), "register with agent mail", "PROMPT-MARK")
}

// bd-405pc: with no user prompt, the bootstrap, CASS and recovery prompts are
// each sent on their own, and each is held back from an exited agent. This one
// is up for a second first, so a check right before each send isn't enough.
func TestClosure_SpawnWithholdsEveryPromptKind(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{"claude": standInStaysUp, "codex": "sleep 1\n" + standInExits},
		"\n[recovery]\nenabled = true\nauto_inject_on_spawn = true\ninclude_agent_mail = false\ninclude_beads_context = false\ninclude_cm_memories = false\n")
	repo := env.project(t, "kinds")
	bin := filepath.Join(env.root, "bin")
	writeFile(t, filepath.Join(bin, "cass"), "#!/bin/sh\necho '{\"count\":1,\"total_matches\":1,\"hits\":[{\"title\":\"CASS-MARK\",\"agent\":\"claude\",\"score\":9}]}'\n")
	if err := os.Chmod(filepath.Join(bin, "cass"), 0o755); err != nil {
		t.Fatal(err)
	}
	env.set("PATH", bin+":"+os.Getenv("PATH"))
	store := checkpoint.NewStorageWithDir(filepath.Join(env.vars["HOME"], checkpoint.DefaultCheckpointDir))
	if err := store.Save(&checkpoint.Checkpoint{
		Version: 1, ID: checkpoint.GenerateID("mark"), Name: "mark", Description: "RECOVERY-MARK",
		SessionName: "kinds", WorkingDir: repo, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	run := env.runHelper("execute", "", "spawn", "kinds", "--cc=1", "--cod=1", "--cass-context=anything", "--json")

	marks := []string{"register with agent mail", "CASS-MARK", "RECOVERY-MARK"}
	mustContain(t, "claude input", env.received(t, "claude"), marks...)
	mustNotContain(t, "exited pane", env.screen(t, "kinds", "cod"), marks...)
	if run.code != 1 {
		t.Errorf("exit code = %d, want 1", run.code)
	}
}

// bd-405pc: one of two Codex agents passes its first check and exits while its
// staggered prompt is waiting. Text mode names it, and the post-spawn hook is
// told. The other one stands in for the session monitor, which records a rate
// limit while spawn waits; counting that agent as a success must not undo it.
func TestClosure_SpawnAgentExitsDuringStaggeredWait(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{"codex": "if [ \"$1\" = bad ]; then sleep 5; exit 2; fi\n" +
		"sleep 1; mkdir -p .ntm\n" +
		"echo '{\"state\":{\"openai\":{\"current_delay\":10000000000,\"total_rate_limits\":7}}}' > .ntm/rate_limits.json\n" + standInStaysUp}, "")
	repo := env.project(t, "stagger")
	hookOut := filepath.Join(env.root, "hook-out")
	writeFile(t, filepath.Join(env.configDir, "ntm", "hooks.toml"),
		fmt.Sprintf("[[command_hooks]]\nevent = \"post-spawn\"\ncommand = 'echo \"success=$NTM_SPAWN_SUCCESS\" > \"%s\"'\n", hookOut))

	run := env.runHelper("execute", "", "spawn", "stagger", "--cod=1:good", "--cod=1:bad",
		"--no-cass-context", "--no-recovery", "--prompt=PROMPT-MARK", "--stagger=8s")

	if run.code != 1 {
		t.Errorf("exit code = %d, want 1", run.code)
	}
	mustContain(t, "stderr", run.stderr, "exited during launch: cod in pane 2 (1 of 2 agents)")
	mustNotContain(t, "stdout", run.stdout, "All staggered prompts delivered")
	if got := strings.Count(env.received(t, "codex"), "PROMPT-MARK"); got != 1 {
		t.Errorf("the healthy agent got %d prompts, want 1:\n%s", got, env.received(t, "codex"))
	}
	mustNotContain(t, "exited pane", env.tmux(t, "capture-pane", "-p", "-J", "-S", "-", "-t", "stagger:.2"), "PROMPT-MARK")
	if got := strings.TrimSpace(string(mustReadFile(t, hookOut))); got != "success=false" {
		t.Errorf("post-spawn hook saw %q, want success=false", got)
	}
	var state SpawnState
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(repo, spawnStatePath)), &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Prompts) != 2 || !state.Prompts[0].Sent || state.Prompts[1].Sent || state.CompletedAt.IsZero() {
		t.Errorf("spawn state = %+v, want only the first prompt sent and the batch complete", state.Prompts)
	}
	tracker := ratelimit.NewRateLimitTracker(repo)
	if err := tracker.LoadFromDir(repo); err != nil {
		t.Fatal(err)
	}
	if limits := tracker.GetProviderState("openai"); limits == nil || limits.TotalRateLimits != 7 || limits.TotalSuccesses != 1 {
		t.Errorf("openai state = %+v, want the 7 recorded limits and 1 success", limits)
	}
}

// bd-405pc: an exit that spawn has seen stays an exit. Codex exits at launch,
// and Antigravity when its first prompt arrives, so both miss the user prompt.
// Relaunching them from shell history doesn't make them agents that started.
func TestClosure_SpawnRelaunchedAgentStaysExited(t *testing.T) {
	bash, err := exec.LookPath("bash") // for its history
	if err != nil {
		t.Fatalf("bash is required for this closure test: %v", err)
	}
	relaunched := "if [ -e \"$0.ran\" ]; then echo up > \"$0.relaunched\"\n" + standInStaysUp + "fi\ntouch \"$0.ran\"\n"
	env := newLaunchEnv(t, map[string]string{
		"codex": relaunched + "exit 2\n", "antigravity": relaunched + "read -r line\nexit 2\n", "oc": standInStaysUp,
	}, "")
	env.set("SHELL", bash)
	env.project(t, "relaunch")

	cmd, _, stderr := env.helperCommand("execute", "", "spawn", "relaunch", "--cod=1", "--agy=1", "--oc=1",
		"--no-cass-context", "--no-recovery", "--prompt=PROMPT-MARK", "--stagger=6s")
	stdoutPath := filepath.Join(env.root, "stdout")
	stdout, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	cmd.Stdout = stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	// Spawn is now waiting for the third agent's prompt.
	waitForText(t, stdoutPath, "failed to send prompt to agent 1: exited during launch")
	for paneType, name := range map[string]string{"cod": "codex", "agy": "antigravity"} {
		env.tmux(t, "send-keys", "-t", env.pane(t, "relaunch", paneType), "!?stand-in-"+name+"?", "Enter")
		waitForText(t, env.script(name)+".relaunched", "up")
	}
	_ = cmd.Wait()

	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	mustContain(t, "stderr", stderr.String(), "exited during launch: cod in pane 1, agy in pane 2 (2 of 3 agents)")
	mustContain(t, "oc input", env.received(t, "oc"), "PROMPT-MARK")
	mustNotContain(t, "relaunched input", env.received(t, "codex")+env.received(t, "antigravity"), "PROMPT-MARK")
}

// bd-405pc: an agent that exits before it ever looks idle gets no user prompt,
// and spawn doesn't claim to send it one anyway.
func TestClosure_SpawnAgentExitsDuringIdleWait(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{"codex": "echo loading; sleep 6\n" + standInExits}, "")
	env.project(t, "idlewait")

	run := env.runHelper("execute", "", "spawn", "idlewait", "--cod=1",
		"--no-cass-context", "--no-recovery", "--prompt=PROMPT-MARK")

	if run.code != 1 {
		t.Errorf("exit code = %d, want 1", run.code)
	}
	mustNotContain(t, "stdout", run.stdout, "sending prompt anyway")
	mustNotContain(t, "exited pane", env.screen(t, "idlewait", "cod"), "PROMPT-MARK")
}

// bd-405pc: --assign waits only for running agents, and doesn't take a shell
// whose prompt looks like an idle agent for one.
func TestClosure_SpawnAssignSkipsExitedAgent(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{"claude": standInExits, "codex": standInStaysUp}, "")
	writeFile(t, filepath.Join(env.vars["HOME"], ".profile"), "PS1='> '\n") // the shell looks idle
	env.project(t, "assign")

	run := env.runHelper("execute", "", "spawn", "assign", "--cc=1", "--cod=1",
		"--no-cass-context", "--no-recovery", "--assign", "--init-prompt=INIT-MARK", "--ready-timeout=10s", "--json")

	mustContain(t, "codex input", env.received(t, "codex"), "INIT-MARK")
	mustNotContain(t, "exited pane", env.screen(t, "assign", "cc"), "INIT-MARK")
	if run.code != 1 {
		t.Errorf("exit code = %d, want 1", run.code)
	}
	if got := parseSpawnOutput(t, run.stdout).Init.AgentsReached; got != 1 {
		t.Errorf("init prompt reached %d agents, want 1", got)
	}

	// With no agent left there is nothing to wait for.
	env.project(t, "allgone")
	start := time.Now()
	run = env.runHelper("execute", "", "spawn", "allgone", "--cc=1",
		"--no-cass-context", "--no-recovery", "--assign", "--init-prompt=INIT-MARK", "--ready-timeout=120s", "--json")
	if took := time.Since(start); run.code != 1 || took > 100*time.Second {
		t.Errorf("exit code = %d after %s, want 1 without waiting for --ready-timeout", run.code, took)
	}
	mustNotContain(t, "exited pane", env.screen(t, "allgone", "cc"), "INIT-MARK")
}

// bd-405pc: agents that exit during the assign phase are typed nothing more.
// Codex exits during the ready wait, Antigravity while the init prompt is being
// sent, and OpenCode while work is being handed out.
func TestClosure_SpawnAssignLateExits(t *testing.T) {
	// The last two read their input until Claude, on being sent a mark, kills
	// them. Spawn sends to both Claudes first, so they are gone by their turn.
	killable := "echo $$ > \"$0.pid\"\n" + standInStaysUp
	env := newLaunchEnv(t, map[string]string{
		"claude": "stop() { read -r pid < \"${0%/*}/stand-in-$1.sh.pid\" && kill \"$pid\"; } 2>/dev/null\n" +
			"printf '> '\nwhile IFS= read -r line; do\n" +
			"case $line in *INIT-MARK*) stop antigravity ;; *WORK-MARK*) stop oc ;; esac\n" +
			"printf '%s\\n' \"$line\" >> \"$0.received.log\"; printf '> '; done\n",
		"codex": "sleep 6\n" + standInExits, "antigravity": killable, "oc": killable,
	}, "")
	writeFile(t, filepath.Join(env.vars["HOME"], ".profile"), "PS1='> '\n") // the shells look idle
	bin := filepath.Join(env.root, "bin")
	for name, body := range map[string]string{
		"bv": "exit 1\n",
		"br": "case \"$*\" in *ready*) echo '[{\"id\":\"bd-1\",\"title\":\"WORK-MARK\",\"priority\":1},{\"id\":\"bd-2\",\"title\":\"WORK-MARK\",\"priority\":1},{\"id\":\"bd-3\",\"title\":\"WORK-MARK\",\"priority\":1}]' ;; *) exit 1 ;; esac\n",
	} {
		writeFile(t, filepath.Join(bin, name), "#!/bin/sh\n"+body)
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env.set("PATH", bin+":"+os.Getenv("PATH"))
	env.project(t, "late")

	run := env.runHelper("execute", "", "spawn", "late", "--cc=2", "--cod=1", "--agy=1", "--oc=1",
		"--no-cass-context", "--no-recovery", "--assign", "--strategy=round-robin", "--init-prompt=INIT-MARK", "--ready-timeout=30s", "--json")

	if run.code != 1 {
		t.Errorf("exit code = %d, want 1", run.code)
	}
	mustNotContain(t, "codex pane", env.screen(t, "late", "cod"), "INIT-MARK", "WORK-MARK")
	mustNotContain(t, "antigravity pane", env.screen(t, "late", "agy"), "INIT-MARK", "WORK-MARK")
	mustNotContain(t, "opencode pane", env.screen(t, "late", "oc"), "WORK-MARK")
	want := map[string]string{"user": "", "claude": "running", "codex": "exited", "agy": "exited", "oc": "exited"}
	if got := paneStatuses(t, run.stdout); !maps.Equal(got, want) {
		t.Errorf("statuses = %v, want %v", got, want)
	}
	response := parseSpawnOutput(t, run.stdout)
	if got := response.Init.AgentsReached; got != 3 {
		t.Errorf("init prompt reached %d agents, want the 2 Claudes and OpenCode", got)
	}
	var work []string
	for _, item := range response.Assign.Assignments {
		work = append(work, fmt.Sprintf("%s:%t", item.AgentType, item.PromptSent))
	}
	if got := strings.Join(work, " "); got != "claude:true claude:true oc:false" {
		t.Errorf("work = %q, want it sent to the 2 Claudes only", got)
	}
	for _, mark := range []string{"INIT-MARK", "WORK-MARK"} {
		if got := strings.Count(env.received(t, "claude"), mark); got != 2 {
			t.Errorf("the Claudes got %s %d times, want 2:\n%s", mark, got, env.received(t, "claude"))
		}
	}
}

// bd-405pc: an exit report belongs to the spawn that made it. Both agents of a
// first spawn exit. Codex is then started by hand, and a second spawn that
// launches only Claude must not take Codex for an exited agent.
func TestClosure_SpawnAssignIgnoresEarlierSpawnsExits(t *testing.T) {
	untilFixed := "[ -e \"${0%/*}/fixed\" ] || exit 2\n" + standInStaysUp
	env := newLaunchEnv(t, map[string]string{"claude": untilFixed, "codex": untilFixed}, "")
	env.project(t, "reused")
	if run := env.runHelper("execute", "", "spawn", "reused", "--cc=1", "--cod=1", "--no-cass-context", "--no-recovery", "--json"); run.code != 1 {
		t.Fatalf("first spawn: exit code = %d, want 1\n%s%s", run.code, run.stdout, run.stderr)
	}
	writeFile(t, filepath.Join(env.root, "fixed"), "")
	env.tmux(t, "send-keys", "-t", env.pane(t, "reused", "cod"), "'"+env.script("codex")+"'", "Enter")

	run := env.runHelper("execute", "", "spawn", "reused", "--cc=1",
		"--no-cass-context", "--no-recovery", "--assign", "--init-prompt=INIT-MARK", "--ready-timeout=20s", "--json")

	if run.err != nil {
		t.Errorf("second spawn failed: %v", run.err)
	}
	mustContain(t, "claude input", env.received(t, "claude"), "INIT-MARK")
	mustContain(t, "codex input", env.received(t, "codex"), "INIT-MARK")
}

// bd-405pc: resume --spawn still hands over to the agents that are running, and
// says in both output modes that one wasn't.
func TestClosure_ResumeSpawnSkipsExitedAgent(t *testing.T) {
	env := newLaunchEnv(t, map[string]string{"claude": standInStaysUp, "codex": standInExits}, "")
	for i, session := range []string{"resumed", "resumedjson"} {
		repo := env.project(t, session)
		path := filepath.Join(repo, ".ntm", "handoffs", session, "handoff.yaml")
		writeFile(t, path, "version: \"1.0\"\nsession: "+session+"\ndate: \"2026-12-31\"\ncreated_at: 2026-12-31T00:00:00Z\nstatus: complete\noutcome: SUCCEEDED\ngoal: HANDOFF-"+session+"\nnow: carry on\n")
		args := []string{"resume", session, "--from", path, "--spawn", "--cc=1", "--cod=1"}
		if i == 1 {
			args = append(args, "--json")
		}

		run := env.runHelper("execute", "", args...)

		mustContain(t, "claude input", env.received(t, "claude"), "HANDOFF-"+session)
		mustNotContain(t, "exited pane", env.screen(t, session, "cod"), "HANDOFF-", "register with agent mail")
		if run.code != 1 {
			t.Errorf("%s: exit code = %d, want 1", session, run.code)
		}
		if i == 0 {
			mustContain(t, "stderr", run.stderr, "exited during launch: cod in pane 2")
			continue
		}
		// Spawn's own text comes first on stdout, as it did before.
		var result ResumeResult
		start := strings.Index(run.stdout, "\n{")
		if start < 0 {
			t.Fatalf("no JSON in %q", run.stdout)
		}
		if err := json.Unmarshal([]byte(run.stdout[start:]), &result); err != nil {
			t.Fatalf("parse %q: %v", run.stdout[start:], err)
		}
		if result.Success || !strings.Contains(result.Error, "exited during launch: cod in pane 2") || result.SpawnInfo == nil || result.SpawnInfo.PaneCount != 1 {
			t.Errorf("result = %+v, want a failure that names cod and 1 pane served", result)
		}
	}
}

// bd-405pc: an exited agent isn't announced as started, and only the Codex
// agent that stayed up counts as an OpenAI success.
func TestSpawnSessionLogic_ExitedAgentEvents(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	socketDir, err := os.MkdirTemp("/tmp", "ntmtx")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir()) // the audit log and the panes' shells use it
	t.Setenv("TMUX_TMPDIR", socketDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("SHELL", "/bin/sh")
	t.Cleanup(func() {
		_, _ = tmux.DefaultClient.Run("kill-server")
		_ = os.RemoveAll(socketDir)
	})

	oldCfg, oldJSON := cfg, jsonOutput
	t.Cleanup(func() { cfg, jsonOutput = oldCfg, oldJSON })
	cfg = newTmuxIntegrationTestConfig(t.TempDir())
	jsonOutput = true
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = `{{if eq .Model "bad"}}/bin/false{{else}}/bin/cat{{end}}`

	const session = "ntm-test-launch-events"
	dir := filepath.Join(cfg.ProjectsBase, session)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	got := map[string]string{}
	t.Cleanup(events.SubscribeAll(func(e events.BusEvent) {
		if w, ok := e.(events.WebhookEvent); ok && w.Session == session && w.Agent != "" {
			mu.Lock()
			defer mu.Unlock()
			got[w.Agent+" "+w.Details["model"]] = w.Type
		}
	}))

	_, err = captureStdout(t, func() error {
		return spawnSessionLogic(SpawnOptions{
			Session: session, UserPane: true, CCCount: 1, CodCount: 2,
			Agents: []FlatAgent{
				{Type: AgentTypeClaude, Index: 1, Model: "good"},
				{Type: AgentTypeCodex, Index: 1, Model: "bad"},
				{Type: AgentTypeCodex, Index: 2, Model: "good"},
			},
		})
	})
	if !errors.Is(err, errJSONFailure) {
		t.Errorf("error = %v, want errJSONFailure", err)
	}
	want := map[string]string{
		"cc good":  events.WebhookAgentStarted,
		"cod bad":  events.WebhookAgentError,
		"cod good": events.WebhookAgentStarted,
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		done := maps.Equal(got, want)
		mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if !maps.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	mu.Unlock()
	tracker := ratelimit.NewRateLimitTracker(dir)
	if err := tracker.LoadFromDir(dir); err != nil {
		t.Fatal(err)
	}
	if state := tracker.GetProviderState("openai"); state == nil || state.TotalSuccesses != 1 {
		t.Errorf("openai state = %+v, want 1 success", state)
	}
}
```

Run
`go test ./internal/cli -count=1 -timeout 15m -run 'TestClosure_Spawn(Withholds|SlowShell|Unknown|AgentExits|Relaunched|Assign)|TestClosure_ResumeSpawnSkips|TestSpawnSessionLogic_ExitedAgentEvents'`

| Test | Failure seen on the current code |
|---|---|
| 7 WithholdsPromptsFromExitedAgent | statuses are all empty; exit code 0; dead pane has "register with agent mail" and "PROMPT-MARK" |
| 8 SlowShellIsNotAFailure | status is empty (prompt delivery already works: regression guard) |
| 9 UnknownLaunchStillGetsPrompts | status is empty (prompt delivery already works: regression guard) |
| 10 WithholdsEveryPromptKind | dead pane has the bootstrap, CASS and recovery text; exit code 0 |
| 11 AgentExitsDuringStaggeredWait | exit code 0; stdout claims all prompts were delivered; dead pane has the prompt; hook saw `success=true`; both prompts marked sent; 0 successes, not 1 (the 7 limits are kept: regression guard) |
| 12 RelaunchedAgentStaysExited | stdout never has "failed to send prompt to agent 1: exited during launch" (takes 60 s) |
| 13 AgentExitsDuringIdleWait | exit code 0; stdout has "sending prompt anyway"; dead pane has the prompt |
| 14 to 17 | see Behaviors 3 and 4 |
| 18 ExitedAgentEvents | nil error; `agent.started` for the exited Codex; 2 OpenAI successes, not 1 |

Then add the `testing/synctest` import and append the unit tests. The package does not build:
`undefined: waitForAgentLaunch`, `undefined: recordCodexSuccesses`, and too many arguments for
`waitForPaneAgentIdle`.

```go
// bd-405pc: waitForAgentLaunch against a fake clock.
func TestWaitForAgentLaunch(t *testing.T) {
	const unknown, running, exited = tmux.LaunchUnknown, tmux.LaunchRunning, tmux.LaunchExited
	type change struct {
		at    time.Duration
		state tmux.LaunchState
	}
	tests := []struct {
		name    string
		changes []change // the state from each time on
		want    tmux.LaunchState
		within  [2]time.Duration
	}{
		{"exits before the first check", []change{{0, exited}}, exited, [2]time.Duration{0, 0}},
		{"exits just after the first check", []change{{0, running}, {50 * time.Millisecond, exited}}, exited, [2]time.Duration{0, 200 * time.Millisecond}},
		{"exits just before it has settled", []change{{0, running}, {1900 * time.Millisecond, exited}}, exited, [2]time.Duration{1900 * time.Millisecond, 2 * time.Second}},
		{"stays up", []change{{0, running}}, running, [2]time.Duration{2 * time.Second, 2200 * time.Millisecond}},
		{"shell is slow, agent stays up", []change{{0, unknown}, {10 * time.Second, running}}, running, [2]time.Duration{12 * time.Second, 12200 * time.Millisecond}},
		{"shell is slow, agent exits", []change{{0, unknown}, {10 * time.Second, exited}}, exited, [2]time.Duration{10 * time.Second, 10200 * time.Millisecond}},
		{"starts just before the deadline", []change{{0, unknown}, {29900 * time.Millisecond, running}}, running, [2]time.Duration{31900 * time.Millisecond, 32200 * time.Millisecond}},
		{"never reports", []change{{0, unknown}}, unknown, [2]time.Duration{30 * time.Second, 30200 * time.Millisecond}},
		{"tmux fails for a moment", []change{{0, running}, {time.Second, unknown}, {1500 * time.Millisecond, running}}, running, [2]time.Duration{2 * time.Second, 2200 * time.Millisecond}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				got := waitForAgentLaunch(func() tmux.LaunchState {
					state := unknown
					for _, c := range tt.changes {
						if time.Since(start) >= c.at {
							state = c.state
						}
					}
					return state
				}, agentLaunchTimeout, agentLaunchSettle)
				elapsed := time.Since(start)
				if got != tt.want || elapsed < tt.within[0] || elapsed > tt.within[1] {
					t.Fatalf("got %s after %s, want %s within %v", got, elapsed, tt.want, tt.within)
				}
			})
		})
	}
}

// bd-405pc: for any sequence of states, the wait ends in bounded time, reports
// an exit exactly when it saw one, and never calls an agent running that
// hasn't been up for the settle time.
func TestWaitForAgentLaunch_Properties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Mostly not exited, so that long sequences are common.
		states := rapid.SliceOfN(rapid.SampledFrom([]tmux.LaunchState{
			tmux.LaunchUnknown, tmux.LaunchUnknown, tmux.LaunchUnknown, tmux.LaunchUnknown,
			tmux.LaunchRunning, tmux.LaunchRunning, tmux.LaunchRunning, tmux.LaunchRunning,
			tmux.LaunchExited,
		}), 1, 40).Draw(rt, "states")
		var got, last tmux.LaunchState
		var took, up time.Duration
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			var firstRunning time.Time
			calls := 0
			got = waitForAgentLaunch(func() tmux.LaunchState {
				last = states[min(calls, len(states)-1)]
				calls++
				if last == tmux.LaunchRunning && firstRunning.IsZero() {
					firstRunning = time.Now()
				}
				return last
			}, agentLaunchTimeout, agentLaunchSettle)
			took, up = time.Since(start), time.Since(firstRunning)
		})
		if got != last {
			rt.Fatalf("got %s, but the last state seen was %s", got, last)
		}
		if got == tmux.LaunchRunning && up < agentLaunchSettle {
			rt.Fatalf("called running after %s", up)
		}
		if limit := agentLaunchTimeout + agentLaunchSettle + 2*agentLaunchPoll; took > limit {
			rt.Fatalf("took %s, more than %s", took, limit)
		}
	})
}

// bd-405pc: an agent that exits ends the idle wait, which otherwise lasts 30
// seconds. The clock is fake. No tmux server runs, so the screen is never idle.
func TestWaitForPaneAgentIdle_EndsWhenAgentExits(t *testing.T) {
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		idle := waitForPaneAgentIdle("%1", string(AgentTypeCodex), func() tmux.LaunchState {
			if time.Since(start) >= 200*time.Millisecond {
				return tmux.LaunchExited
			}
			return tmux.LaunchRunning
		}, 30*time.Second)
		if took := time.Since(start); idle || took > time.Second {
			t.Fatalf("idle = %t after %s, want false within 1s", idle, took)
		}
	})
}

// bd-405pc: recording Codex launches keeps what the session monitor saved, and
// leaves a file that can't be read as it is.
func TestRecordCodexSuccesses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".ntm", "rate_limits.json")
	if err := recordCodexSuccesses(dir, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("recording no successes wrote a file (%v)", err)
	}

	writeFile(t, path, `{"state":{"openai":{"current_delay":10000000000,"total_rate_limits":7,"total_successes":3}}}`)
	if err := recordCodexSuccesses(dir, 2); err != nil {
		t.Fatal(err)
	}
	tracker := ratelimit.NewRateLimitTracker(dir)
	if err := tracker.LoadFromDir(dir); err != nil {
		t.Fatal(err)
	}
	if state := tracker.GetProviderState("openai"); state == nil || state.TotalRateLimits != 7 || state.TotalSuccesses != 5 {
		t.Errorf("openai state = %+v, want 7 limits and 5 successes", state)
	}

	writeFile(t, path, "{broken")
	if err := recordCodexSuccesses(dir, 1); err == nil {
		t.Error("no error for a file that can't be read")
	}
	if got := string(mustReadFile(t, path)); got != "{broken" {
		t.Errorf("the file was replaced: %q", got)
	}
}
```

#### 🟢 Green: `internal/output/schema.go:82`
```diff
--- a/internal/output/schema.go
+++ b/internal/output/schema.go
@@ -79,7 +79,7 @@
 	Width               int     `json:"width,omitempty"`
 	Height              int     `json:"height,omitempty"`
 	Command             string  `json:"command,omitempty"`
-	Status              string  `json:"status,omitempty"`          // idle, working, error
+	Status              string  `json:"status,omitempty"`          // spawn: running, exited, unknown
 	PromptDelayMs       int64   `json:"prompt_delay_ms,omitempty"` // Stagger delay in milliseconds
 	ContextTokens       int     `json:"context_tokens,omitempty"`
 	ContextLimit        int     `json:"context_limit,omitempty"`
```

#### 🟢 Green: `internal/cli/spawn.go`
Apply this together with Behavior 3's two diffs. What each part does:

| Part | Job |
|---|---|
| `launchState` | The only reader of the state in spawn. Keeps an exit it has seen. The goroutines share its `sync.Map`. |
| `sendPrompt` | The only way the goroutines send a prompt. Asks `launchState` first. |
| `checkLaunches` | Sets each agent's state, the audit count and the error. Has no other effect, so it can run twice. |
| `hasExited` | What the assign phase asks. Reads the state each time, only for panes this spawn launched. |
| `recordCodexSuccesses` | Reads the rate-limit file again, adds the successes, saves once. |

```diff
--- a/internal/cli/spawn.go
+++ b/internal/cli/spawn.go
@@ -1614,6 +1614,7 @@
 	auditSessionCreated := false
 	auditPanesAdded := 0
 	auditAgentsLaunched := 0
+	auditAgentsExited := 0
 	_ = audit.LogEvent(opts.Session, audit.EventTypeSpawn, audit.ActorUser, "session.spawn", map[string]interface{}{
 		"phase":              "start",
 		"session":            opts.Session,
@@ -1636,6 +1637,7 @@
 			"session_created": auditSessionCreated,
 			"panes_added":     auditPanesAdded,
 			"agents_launched": auditAgentsLaunched,
+			"agents_exited":   auditAgentsExited,
 			"success":         err == nil,
 			"duration_ms":     time.Since(auditStart).Milliseconds(),
 			"working_dir":     dir,
@@ -1934,9 +1936,25 @@
 		personaPromptSource string
 		command             string
 		promptDelay         time.Duration // Stagger delay before prompt delivery
+		launch              tmux.LaunchState
 	}
 	var launchedAgents []launchedAgent
 
+	// launchState reads how the launch in a pane went. An exit, once seen, is
+	// final: that agent's prompts are withheld, so relaunching it doesn't make
+	// it an agent that started. The prompt goroutines use this too.
+	var exitSeen sync.Map
+	launchState := func(paneID string) tmux.LaunchState {
+		if _, seen := exitSeen.Load(paneID); seen {
+			return tmux.LaunchExited
+		}
+		state := tmux.GetLaunchState(paneID)
+		if state == tmux.LaunchExited {
+			exitSeen.Store(paneID, true)
+		}
+		return state
+	}
+
 	// Lazily-loaded Agent Mail session registry. Used to resolve each pane's
 	// Agent Mail identity *before* launch so the name can be threaded into the
 	// pane title and the AGENT_NAME env var. Loaded once, reused across panes.
@@ -2354,15 +2372,13 @@
 		// that is the key the agent was registered under with Agent Mail.
 		installStopHookIfActive(cfg, agent.Type, workingDir, dir, codexNotices)
 
+		cmd, err = tmux.TrackLaunch(pane.ID, cmd)
+		if err != nil {
+			return outputError(fmt.Errorf("preparing to launch %s agent: %w", agent.Type, err))
+		}
 		if err := tmux.SendKeys(pane.ID, cmd, true); err != nil {
 			return outputError(fmt.Errorf("launching %s agent: %w", agent.Type, err))
 		}
-		if rateLimitTracker != nil && agent.Type == AgentTypeCodex {
-			rateLimitTracker.RecordSuccess("openai")
-			if err := rateLimitTracker.SaveToDir(dir); err != nil && !IsJSONOutput() {
-				output.PrintWarningf("Failed to persist rate limit history: %v", err)
-			}
-		}
 
 		// Parallelize post-launch setup and prompt delivery
 		// This prevents sequential blocking and ensures correct ordering (Context -> Prompt)
@@ -2383,6 +2399,20 @@
 		go func(paneID, paneTitle string, idx int, agentType AgentType, agent FlatAgent, panePrompt string, hasPrompt bool, agentMailName string) {
 			defer setupWg.Done()
 
+			// Type nothing until the agent has stayed up for a moment, or the
+			// text would go to the shell an exited agent leaves behind. An
+			// unknown state still gets its prompts, as in #158.
+			paneLaunch := func() tmux.LaunchState { return launchState(paneID) }
+			if waitForAgentLaunch(paneLaunch, agentLaunchTimeout, agentLaunchSettle) == tmux.LaunchExited {
+				return // reported once every pane's setup has finished
+			}
+			sendPrompt := func(prompt string) error {
+				if paneLaunch() == tmux.LaunchExited {
+					return errAgentExited
+				}
+				return sendPromptWithDoubleEnterForAgent(paneID, prompt, tmux.AgentType(agentType))
+			}
+
 			// Gemini post-spawn setup: auto-select Pro model
 			if agentType == AgentTypeGemini && cfg.GeminiSetup.AutoSelectProModel {
 				geminiCfg := gemini.SetupConfig{
@@ -2412,7 +2442,7 @@
 			if agentMailName != "" {
 				firstPrompt := fmt.Sprintf("register with agent mail. use %s for your name", agentMailName)
 				time.Sleep(150 * time.Millisecond)
-				if err := sendPromptWithDoubleEnterForAgent(paneID, firstPrompt, tmux.AgentType(agentType)); err != nil && !IsJSONOutput() {
+				if err := sendPrompt(firstPrompt); err != nil && !IsJSONOutput() {
 					fmt.Printf("⚠ Warning: failed to send Agent Mail bootstrap prompt for agent %d: %v\n", idx, err)
 				}
 			}
@@ -2423,7 +2453,7 @@
 			if cassContext != "" && !hasPrompt {
 				// Wait a bit for agent to start (simple heuristic)
 				time.Sleep(500 * time.Millisecond)
-				if err := sendPromptWithDoubleEnterForAgent(paneID, cassContext, tmux.AgentType(agentType)); err != nil {
+				if err := sendPrompt(cassContext); err != nil {
 					if !IsJSONOutput() {
 						fmt.Printf("⚠ Warning: failed to inject context for agent %d: %v\n", idx, err)
 					}
@@ -2438,7 +2468,7 @@
 				if recoveryPrompt != "" {
 					// Small delay to let agent initialize or after CASS
 					time.Sleep(300 * time.Millisecond)
-					if err := sendPromptWithDoubleEnterForAgent(paneID, recoveryPrompt, tmux.AgentType(agentType)); err != nil {
+					if err := sendPrompt(recoveryPrompt); err != nil {
 						if !IsJSONOutput() {
 							fmt.Printf("⚠ Warning: failed to inject recovery context for agent %d: %v\n", idx, err)
 						}
@@ -2475,15 +2505,17 @@
 					// fire-and-forget on timeout so we keep the original
 					// "always send" behavior — better to over-deliver than to
 					// silently drop. (#158)
-					if !waitForPaneAgentIdle(paneID, string(agentType), 30*time.Second) && !IsJSONOutput() {
+					idle := waitForPaneAgentIdle(paneID, string(agentType), paneLaunch, 30*time.Second)
+					if !idle && paneLaunch() != tmux.LaunchExited && !IsJSONOutput() {
 						fmt.Printf("⚠ Warning: timed out waiting for %s agent %d to become idle; sending prompt anyway\n", agentType, idx)
 					}
 				}
 
-				if err := sendPromptWithDoubleEnterForAgent(paneID, finalPrompt, tmux.AgentType(agentType)); err != nil {
+				if err := sendPrompt(finalPrompt); err != nil {
 					if !IsJSONOutput() {
 						fmt.Printf("⚠ Warning: failed to send prompt to agent %d: %v\n", idx, err)
 					}
+					return
 				}
 
 				// Update spawn state (only for staggered mode where we track progress)
@@ -2641,8 +2673,56 @@
 		return outputError(err)
 	}
 
+	// checkLaunches records how each launch went so far. Setup and the assign
+	// phase can each take a minute, so it runs after both.
+	var launchErr error
+	checkLaunches := func() {
+		var exited []string
+		for i := range launchedAgents {
+			agent := &launchedAgents[i]
+			agent.launch = launchState(agent.paneID)
+			if agent.launch == tmux.LaunchExited {
+				exited = append(exited, fmt.Sprintf("%s in pane %d", agent.agentType, agent.paneIndex))
+			}
+		}
+		auditAgentsExited = len(exited)
+		if len(exited) > 0 {
+			launchErr = fmt.Errorf("%w: %s (%d of %d agents); the pane shows why",
+				errAgentExited, strings.Join(exited, ", "), len(exited), len(launchedAgents))
+		}
+	}
+	checkLaunches()
+
+	// hasExited is asked again right before the assign phase types into a pane.
+	// It answers only for panes this spawn launched: in a reused session,
+	// another pane can hold the report of a launch that has since been replaced.
+	hasExited := func(paneID string) bool {
+		for _, agent := range launchedAgents {
+			if agent.paneID == paneID {
+				return launchState(paneID) == tmux.LaunchExited
+			}
+		}
+		return false
+	}
+
+	codexStarted := 0
+	for _, agent := range launchedAgents {
+		if agent.launch == tmux.LaunchUnknown && !IsJSONOutput() {
+			output.PrintWarningf("Could not tell whether the %s agent in pane %d started", agent.agentType, agent.paneIndex)
+		}
+		if agent.launch != tmux.LaunchExited && agent.agentType == string(AgentTypeCodex) {
+			codexStarted++
+		}
+	}
+	if launchErr != nil && !IsJSONOutput() {
+		output.PrintWarning(launchErr.Error())
+	}
+	if err := recordCodexSuccesses(dir, codexStarted); err != nil && !IsJSONOutput() {
+		output.PrintWarningf("Failed to persist rate limit history: %v", err)
+	}
+
 	if maxStaggerDelay > 0 {
-		if !IsJSONOutput() {
+		if !IsJSONOutput() && spawnState.PendingCount() == 0 {
 			fmt.Println("✓ All staggered prompts delivered")
 		}
 		// Clean up spawn state file now that all prompts are sent
@@ -2690,12 +2770,16 @@
 	))
 
 	for _, agent := range launchedAgents {
+		eventType, message := events.WebhookAgentStarted, fmt.Sprintf("Agent started (%s)", agent.agentType)
+		if agent.launch == tmux.LaunchExited {
+			eventType, message = events.WebhookAgentError, fmt.Sprintf("Agent exited during launch (%s)", agent.agentType)
+		}
 		events.DefaultEmitter().Emit(events.NewWebhookEvent(
-			events.WebhookAgentStarted,
+			eventType,
 			opts.Session,
 			agent.paneID,
 			agent.agentType,
-			fmt.Sprintf("Agent started (%s)", agent.agentType),
+			message,
 			map[string]string{
 				"project_dir":    dir,
 				"pane_index":     fmt.Sprintf("%d", agent.paneIndex),
@@ -2709,6 +2793,9 @@
 	// Emit analytics events (JSONL) for session creation and agent spawns.
 	events.EmitSessionCreate(opts.Session, opts.CCCount, opts.CodCount, opts.GmiCount, opts.AgyCount, opts.CursorCount, opts.WindsurfCount, opts.AiderCount, opts.OpencodeCount, opts.OllamaCount, dir, opts.RecipeName)
 	for _, agent := range launchedAgents {
+		if agent.launch == tmux.LaunchExited {
+			continue
+		}
 		events.Emit(events.EventAgentSpawn, opts.Session, events.AgentSpawnData{
 			AgentType: agent.agentType,
 			Model:     agent.resolvedModel,
@@ -2725,7 +2812,9 @@
 		paneDelays := make(map[int]time.Duration)
 		panePersonas := make(map[int]string)
 		panePersonaPromptSources := make(map[int]string)
+		paneLaunches := make(map[int]tmux.LaunchState)
 		for _, agent := range launchedAgents {
+			paneLaunches[agent.paneIndex] = agent.launch
 			paneDelays[agent.paneIndex] = agent.promptDelay
 			if agent.persona != "" {
 				panePersonas[agent.paneIndex] = agent.persona
@@ -2749,6 +2838,7 @@
 				Width:               p.Width,
 				Height:              p.Height,
 				Command:             p.Command,
+				Status:              string(paneLaunches[p.Index]),
 				PromptDelayMs:       paneDelays[p.Index].Milliseconds(),
 			}
 			incrementAgentCounts(&agentCounts, p.Type)
@@ -2795,10 +2885,22 @@
 			ProfileSet:          opts.ProfileSetName,
 		}
 
+		// The response is printed in full even when an agent exited; the exit
+		// code then says that not every agent started.
+		printResponse := func(v any) error {
+			if err := output.PrintJSON(v); err != nil {
+				return err
+			}
+			if launchErr != nil {
+				return errors.Join(errJSONFailure, launchErr)
+			}
+			return nil
+		}
+
 		// If assignment is enabled, wait for agents and run assignment phase
 		if opts.Assign {
 			// Wait for agents to become ready
-			readyCount, waitErr := waitForAgentsReady(opts.Session, opts.AssignReadyTimeout)
+			readyCount, waitErr := waitForAgentsReady(opts.Session, hasExited, opts.AssignReadyTimeout)
 
 			var assignResult *AssignOutputEnhanced
 			var assignErrors []string
@@ -2809,7 +2911,7 @@
 
 			var initResult *SpawnInitResult
 			if opts.InitPrompt != "" {
-				agentsReached, initErr := sendInitPromptToReadyAgents(opts.Session, opts.InitPrompt, opts.InitPromptWithAgentName)
+				agentsReached, initErr := sendInitPromptToReadyAgents(opts.Session, hasExited, opts.InitPrompt, opts.InitPromptWithAgentName)
 				initResult = &SpawnInitResult{
 					PromptSent:    initErr == nil,
 					AgentsReached: agentsReached,
@@ -2820,7 +2922,7 @@
 			}
 
 			// Run assignment phase (even if ready wait timed out)
-			result, err := runAssignmentPhase(opts.Session, opts)
+			result, err := runAssignmentPhase(opts.Session, hasExited, opts)
 			if err != nil {
 				assignErrors = append(assignErrors, fmt.Sprintf("assignment failed: %v", err))
 			} else {
@@ -2841,10 +2943,19 @@
 				}
 				assignResult.Errors = append(assignResult.Errors, assignErrors...)
 			}
-			return output.PrintJSON(combinedResult)
+			// An agent can have exited since the response was built.
+			checkLaunches()
+			for _, agent := range launchedAgents {
+				for i, p := range finalPanes {
+					if p.ID == agent.paneID {
+						paneResponses[i].Status = string(agent.launch)
+					}
+				}
+			}
+			return printResponse(combinedResult)
 		}
 
-		return output.PrintJSON(spawnResponse)
+		return printResponse(spawnResponse)
 	}
 
 	// Print "What's next?" suggestions
@@ -2887,7 +2998,7 @@
 			}
 		}
 		hookCtx.AdditionalEnv["NTM_PANE_TITLES"] = strings.Join(paneTitles, ",")
-		hookCtx.AdditionalEnv["NTM_SPAWN_SUCCESS"] = "true"
+		hookCtx.AdditionalEnv["NTM_SPAWN_SUCCESS"] = strconv.FormatBool(launchErr == nil)
 
 		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
 		results, postErr := hookExec.RunHooksForEvent(ctx, hooks.EventPostSpawn, hookCtx)
@@ -2938,7 +3049,7 @@
 		steps := output.NewSteps()
 		steps.Start("Waiting for agents to become ready")
 
-		readyCount, err := waitForAgentsReady(opts.Session, opts.AssignReadyTimeout)
+		readyCount, err := waitForAgentsReady(opts.Session, hasExited, opts.AssignReadyTimeout)
 		if err != nil {
 			steps.Warn()
 			output.PrintWarningf("Ready wait failed: %v (continuing with %d ready agents)", err, readyCount)
@@ -2949,7 +3060,7 @@
 
 		if opts.InitPrompt != "" {
 			steps.Start("Sending init prompt to ready agents")
-			agentsReached, initErr := sendInitPromptToReadyAgents(opts.Session, opts.InitPrompt, opts.InitPromptWithAgentName)
+			agentsReached, initErr := sendInitPromptToReadyAgents(opts.Session, hasExited, opts.InitPrompt, opts.InitPromptWithAgentName)
 			if initErr != nil {
 				steps.Warn()
 				output.PrintWarningf("Init prompt failed: %v", initErr)
@@ -2960,7 +3071,7 @@
 		}
 
 		steps.Start("Assigning work to agents")
-		assignResult, err := runAssignmentPhase(opts.Session, opts)
+		assignResult, err := runAssignmentPhase(opts.Session, hasExited, opts)
 		if err != nil {
 			steps.Warn()
 			output.PrintWarningf("Assignment failed: %v", err)
@@ -2968,9 +3079,10 @@
 			steps.Done()
 			output.PrintInfof("Assigned %d tasks (strategy: %s)", len(assignResult.Assignments), assignResult.Strategy)
 		}
+		checkLaunches()
 	}
 
-	return nil
+	return launchErr
 }
 
 func resolveSpawnPanePrompt(opts SpawnOptions, agentType AgentType, agentOrder int) (string, error) {
@@ -4600,9 +4712,63 @@
 	return manager
 }
 
-// waitForAgentsReady waits for spawned agents to show ready/idle prompts.
-// Returns the number of ready agents and any error.
-func waitForAgentsReady(session string, timeout time.Duration) (int, error) {
+// agentLaunchTimeout is how long spawn waits for a pane's shell to reach the
+// launch command, and agentLaunchSettle is how long the agent must then stay up
+// before anything is typed to it. A rejected option exits within about 150 ms.
+const (
+	agentLaunchTimeout = 30 * time.Second
+	agentLaunchSettle  = 2 * time.Second
+	agentLaunchPoll    = 100 * time.Millisecond
+)
+
+// errAgentExited means an agent exited while spawn was still working with it.
+// The text leaves out "agent exited", which internal/robot reads as an error
+// of whichever agent has it on its screen.
+var errAgentExited = errors.New("exited during launch")
+
+// waitForAgentLaunch polls state until the agent has exited, or has been
+// running for settle. If the launch command hasn't been reached by timeout,
+// it returns tmux.LaunchUnknown.
+func waitForAgentLaunch(state func() tmux.LaunchState, timeout, settle time.Duration) tmux.LaunchState {
+	start := time.Now()
+	var runningSince time.Time
+	for {
+		current := state()
+		switch {
+		case current == tmux.LaunchExited:
+			return current
+		case current == tmux.LaunchRunning && runningSince.IsZero():
+			runningSince = time.Now()
+		case current == tmux.LaunchRunning && time.Since(runningSince) >= settle:
+			return current
+		case current == tmux.LaunchUnknown && time.Since(start) >= timeout:
+			return current
+		}
+		time.Sleep(agentLaunchPoll)
+	}
+}
+
+// recordCodexSuccesses adds n successful Codex launches to the project's rate
+// limit history. It reads the file again first, because the session monitor may
+// have recorded a limit there while spawn waited, and leaves a file that it
+// can't read as it is.
+func recordCodexSuccesses(dir string, n int) error {
+	if n == 0 {
+		return nil
+	}
+	tracker := ratelimit.NewRateLimitTracker(dir)
+	if err := tracker.LoadFromDir(dir); err != nil {
+		return err
+	}
+	for range n {
+		tracker.RecordSuccess("openai")
+	}
+	return tracker.SaveToDir(dir)
+}
+
+// waitForAgentsReady waits for spawned agents to show ready/idle prompts,
+// ignoring the panes skip reports. Returns the number of ready agents and any error.
+func waitForAgentsReady(session string, skip func(paneID string) bool, timeout time.Duration) (int, error) {
 	deadline := time.Now().Add(timeout)
 	pollInterval := 2 * time.Second
 	lastReady := 0
@@ -4615,7 +4781,10 @@
 		}
 
 		readyCount := 0
-		readyPanes, agentCount := collectReadyAgentPanes(panes, tmux.CaptureForStatusDetection)
+		readyPanes, agentCount := collectReadyAgentPanes(panes, skip, tmux.CaptureForStatusDetection)
+		if agentCount == 0 {
+			return 0, errors.New("no agents are running")
+		}
 		readyCount = len(readyPanes)
 
 		lastReady = readyCount
@@ -4640,7 +4809,7 @@
 // `You are agent <session>_<type>_<idx>. Use this name when registering
 // with Agent Mail or referring to yourself.` prepended to `prompt`.
 // See ntm#138.
-func sendInitPromptToReadyAgents(session, prompt string, withAgentName bool) (int, error) {
+func sendInitPromptToReadyAgents(session string, skip func(paneID string) bool, prompt string, withAgentName bool) (int, error) {
 	if strings.TrimSpace(prompt) == "" {
 		return 0, nil
 	}
@@ -4650,12 +4819,16 @@
 		return 0, fmt.Errorf("failed to get panes: %w", err)
 	}
 
-	readyPanes, _ := collectReadyAgentPanes(panes, tmux.CaptureForStatusDetection)
+	readyPanes, _ := collectReadyAgentPanes(panes, skip, tmux.CaptureForStatusDetection)
 
 	agentsReached := 0
 	var errs []string
 
 	for _, pane := range readyPanes {
+		// Each send takes over a second, so this agent may have exited since.
+		if skip(pane.ID) {
+			continue
+		}
 		paneAgentType := detectAgentTypeFromPane(pane)
 		perPanePrompt := prompt
 		if withAgentName {
@@ -4681,13 +4854,13 @@
 	return agentsReached, nil
 }
 
-func collectReadyAgentPanes(panes []tmux.Pane, capture func(string) (string, error)) ([]tmux.Pane, int) {
+func collectReadyAgentPanes(panes []tmux.Pane, skip func(paneID string) bool, capture func(string) (string, error)) ([]tmux.Pane, int) {
 	readyPanes := make([]tmux.Pane, 0, len(panes))
 	agentCount := 0
 
 	for _, pane := range panes {
 		agentType := detectAgentTypeFromPane(pane)
-		if agentType == "user" || agentType == "unknown" {
+		if agentType == "user" || agentType == "unknown" || skip(pane.ID) {
 			continue
 		}
 		agentCount++
@@ -4704,12 +4877,16 @@
 // waitForPaneAgentIdle polls a single pane's scrollback until the agent
 // reaches "idle" (i.e. its welcome banner has been replaced by the input
 // prompt) or the timeout expires. Returns true if the pane became idle in
-// time. Used by the immediate-prompt path in spawn so we no longer race
-// CC's welcome with a fixed 200ms sleep. (#158)
-func waitForPaneAgentIdle(paneID, agentTypeStr string, timeout time.Duration) bool {
+// time, and false at once if launchState says that the agent has exited. Used
+// by the immediate-prompt path in spawn so we no longer race CC's welcome with
+// a fixed 200ms sleep. (#158)
+func waitForPaneAgentIdle(paneID, agentTypeStr string, launchState func() tmux.LaunchState, timeout time.Duration) bool {
 	deadline := time.Now().Add(timeout)
 	pollInterval := 200 * time.Millisecond
 	for {
+		if launchState() == tmux.LaunchExited {
+			return false
+		}
 		scrollback, _ := tmux.CaptureForStatusDetection(paneID)
 		if determineAgentState(scrollback, agentTypeStr) == "idle" {
 			return true
@@ -4721,9 +4898,9 @@
 	}
 }
 
-// runAssignmentPhase executes the assignment phase after spawn.
-// Returns the assignment result or error.
-func runAssignmentPhase(session string, opts SpawnOptions) (*AssignOutputEnhanced, error) {
+// runAssignmentPhase executes the assignment phase after spawn, giving no work
+// to the panes skip reports. Returns the assignment result or error.
+func runAssignmentPhase(session string, skip func(paneID string) bool, opts SpawnOptions) (*AssignOutputEnhanced, error) {
 	// Use opts.AssignVerbose/Quiet if explicitly set, otherwise use JSON-based defaults
 	verbose := opts.AssignVerbose
 	quiet := opts.AssignQuiet
@@ -4747,6 +4924,7 @@
 		Verbose:         verbose,
 		Quiet:           quiet,
 		Timeout:         timeout,
+		SkipPane:        skip,
 	}
 
 	// Get assignment recommendations
```

Run the red command again with `|TestWaitForAgentLaunch|TestWaitForPaneAgentIdle|TestRecordCodexSuccesses`
added to the pattern; all pass except test 17, which needs Behavior 4.

#### 🔵 Refactor
- [x] All four prompts go through `sendPrompt`; nothing in spawn but `launchState` calls `GetLaunchState`.
- [x] The only state the goroutines share is the set of exits that were seen.
- [x] Both JSON returns go through `printResponse`.

### Success Criteria
- [x] Each test fails as listed, then passes.
- [x] `go test -race ./internal/cli -count=1 -timeout 15m -run 'ExitedAgent|AgentExits|RelaunchedAgent|LateExits|WaitForAgentLaunch|WaitForPaneAgentIdle'` is clean.

---

## Behavior 3: `--assign` skips agents that have exited

### Test Specification
**Given** exited agents whose shell prompt looks idle, and healthy agents
**When** spawn runs with `--assign --init-prompt`
**Then** only the healthy agents get the init prompt and work, whenever the others exited; and with no agent left, spawn does not wait for `--ready-timeout`.

**Edge Cases**: all agents exited; an exit during the ready wait, between two init prompts, or between planning and sending work; an old report in a reused session.
**Property**: none; the input is a set of panes with no wider domain.
**Files touched**: `internal/cli/spawn.go`, `internal/cli/assign.go`, `internal/cli/cli_helpers_extra_test.go`, `internal/cli/spawn_test.go`.

Asking once, when the panes are collected, is not enough: each send takes about 1.5 s, so an
agent later in the list can exit before its turn. So both send loops ask again.

#### 🔴 Red
Tests 14 to 16, in the listing above.
Run `go test ./internal/cli -count=1 -run 'TestClosure_SpawnAssign'`.

| Test | Failure seen on the current code |
|---|---|
| 14 AssignSkipsExitedAgent | dead panes have INIT-MARK; init prompt reached 2 agents, not 1; exit code 0. The time limit in its second half passes already; it guards the new early return |
| 15 AssignLateExits | dead panes have INIT-MARK and WORK-MARK; init prompt reached 5 agents, not 3; exit code 0 |
| 16 AssignIgnoresEarlierSpawnsExits | stops at the first spawn, whose exit code is 0, not 1. The second half guards the new code |

#### 🟢 Green: `internal/cli/assign.go`, with the `spawn.go` diff above
```diff
--- a/internal/cli/assign.go
+++ b/internal/cli/assign.go
@@ -850,6 +850,10 @@
 	Timeout         time.Duration
 	ReserveFiles    bool // Reserve file paths via Agent Mail before assignment
 
+	// SkipPane, if set, reports the panes to give no work, such as those whose
+	// agent exited at launch. It is asked again right before each send.
+	SkipPane func(paneID string) bool
+
 	// Direct pane assignment options
 	Pane       int    // Direct pane assignment (-1 = disabled)
 	Force      bool   // Force assignment even if pane busy
@@ -1599,7 +1603,7 @@
 
 	for _, pane := range panes {
 		at := agentTypeForPane(pane)
-		if at == "user" || at == "unknown" {
+		if at == "user" || at == "unknown" || (opts.SkipPane != nil && opts.SkipPane(pane.ID)) {
 			continue
 		}
 
@@ -2628,6 +2632,13 @@
 			}
 			failCount++
 			continue
+		}
+		if opts.SkipPane != nil && opts.SkipPane(paneID) {
+			if !opts.Quiet {
+				fmt.Printf("  ✗ Failed to assign %s to pane %d: its agent has exited\n", item.BeadID, item.Pane)
+			}
+			failCount++
+			continue
 		}
 
 		// Stamp the per-pane NTM-Pane work-token instruction (#199). No-op when
```
Update the existing caller at `internal/cli/cli_helpers_extra_test.go:111`:
```diff
--- a/internal/cli/cli_helpers_extra_test.go
+++ b/internal/cli/cli_helpers_extra_test.go
@@ -108,7 +108,7 @@
 		"%3": "codex> ",
 	}
 
-	ready, totalAgents := collectReadyAgentPanes(panes, func(id string) (string, error) {
+	ready, totalAgents := collectReadyAgentPanes(panes, func(string) bool { return false }, func(id string) (string, error) {
 		return outputs[id], nil
 	})
 
```

#### 🔵 Refactor
- [x] One function, `hasExited`, is passed down. A nil `SkipPane` means "skip none", so other callers of `AssignCommandOptions` need no edit.

### Success Criteria
- [x] Red, then green; `go test ./internal/cli -count=1 -run 'CollectReady|TestClosure_SpawnAssign'`.

---

## Behavior 4: `resume --spawn` hands over to the agents that are running

### Test Specification
**Given** a handoff, one healthy agent and one that exits
**When** `ntm resume --spawn` runs, with and without `--json`
**Then** the healthy agent gets the handoff, the dead pane does not, and the command exits 1 (`success: false` with `error` in JSON).

**Edge Cases**: any other spawn error still stops at once. **Property**: none; fixed input.
**Files touched**: `internal/cli/resume.go`, `internal/cli/spawn_test.go`.

With `--json`, spawn's text lines come before the JSON on stdout. They do today too, and the
test allows for it.

#### 🔴 Red
Test 17. Run `go test ./internal/cli -count=1 -run TestClosure_ResumeSpawnSkips`.
Expected: in both modes the dead pane has the bootstrap text and the handoff, and the exit code
is 0. After Behavior 2, the healthy agent has no handoff instead.

#### 🟢 Green: `internal/cli/resume.go`
```diff
--- a/internal/cli/resume.go
+++ b/internal/cli/resume.go
@@ -349,9 +349,14 @@
 		NoHooks:            true,
 	}
 
-	if err := spawnSessionLogic(opts); err != nil {
-		slog.Error("spawn failed", "session", sessionName, "error", err)
-		return fmt.Errorf("spawn failed: %w", err)
+	// If only some agents exited, the others still need the handoff.
+	spawnErr := spawnSessionLogic(opts)
+	if spawnErr != nil {
+		slog.Error("spawn failed", "session", sessionName, "error", spawnErr)
+		spawnErr = fmt.Errorf("spawn failed: %w", spawnErr)
+		if !errors.Is(spawnErr, errAgentExited) {
+			return spawnErr
+		}
 	}
 
 	// Wait briefly for panes to initialize
@@ -366,7 +371,7 @@
 	var paneIDs []string
 	sentCount := 0
 	for _, pane := range panes {
-		if pane.Type != tmux.AgentUser {
+		if pane.Type != tmux.AgentUser && tmux.GetLaunchState(pane.ID) != tmux.LaunchExited {
 			// Send context to agent panes
 			if err := sendPromptWithDoubleEnter(pane.ID, contextText); err != nil {
 				slog.Warn("failed to send context to pane", "pane", pane.ID, "error", err)
@@ -384,8 +389,8 @@
 	)
 
 	if jsonFormat {
-		return outputResumeJSON(cmd, &ResumeResult{
-			Success: true,
+		result := &ResumeResult{
+			Success: spawnErr == nil,
 			Action:  "spawn",
 			Handoff: info,
 			SpawnInfo: &ResumeSpawnInfo{
@@ -393,7 +398,11 @@
 				PaneCount: sentCount,
 				PaneIDs:   paneIDs,
 			},
-		})
+		}
+		if spawnErr != nil {
+			result.Error = spawnErr.Error()
+		}
+		return outputResumeJSON(cmd, result)
 	}
 
 	fmt.Fprintf(cmd.OutOrStdout(), "Spawned session %q with %d agents and handoff context\n", sessionName, sentCount)
@@ -401,7 +410,7 @@
 	fmt.Fprintf(cmd.OutOrStdout(), "  Goal: %s\n", truncateForDisplay(h.Goal, 60))
 	fmt.Fprintf(cmd.OutOrStdout(), "  Now: %s\n", truncateForDisplay(h.Now, 60))
 
-	return nil
+	return spawnErr
 }
 
 func injectHandoff(cmd *cobra.Command, sessionName string, h *handoff.Handoff,
```

#### 🔵 Refactor
- [x] Partial failure is recognised by `errAgentExited`, not by text.

### Success Criteria
- [x] Red, then green.

---

## Evidence: what was run for this plan
The diffs and test listings were taken out of this document by a script, applied to copies of
the files at `70cbb828`, and compiled with `go test -overlay`, so the repository was not
changed. Every run had a private tmux server, HOME and config.

- All 10 diffs apply with no fuzz. `gofmt` and `go vet` are clean on every changed package, and
  `go build ./cmd/ntm` works.
- **Tests 7 to 18 on the current code: all 12 fail**, with the messages in the tables above.
  Tests 1 to 6 were not run there: they cannot compile.
- **All 18 on the new code: pass.** Tests 1 to 14 and 16 to 18 passed in all four full rounds, at
  load averages of 16 to 31. The last round used the exact text of "Before starting" and the
  commands of Behaviors 1 and 2, and took 4.5 minutes.
- **One failure on the way.** Test 15 failed once in its first form: its stand-ins learned when to
  exit from a file on a stalled disk, and were too late. Spawn was right to send. Claude now
  kills them directly. That form passed all 8 runs, one of them under `-race`. It still relies
  on spawn's two sends to Claude taking longer than a `kill`.
- The closure tests take 3 to 35 s each, about 3 minutes in total. While the disk that holds the
  test folders was stalled, some took 30 to 40 s longer.
- **24 deliberate breakages, each caught:**

| Breakage | Failing test |
|---|---|
| C1: `hasExited` uses the state found after setup | 15 |
| C1: no check right before each init prompt | 15 |
| C1: no check right before each piece of work | 15 |
| C1: launches not checked again after the assign phase | 15 |
| C1: `hasExited` answers for any pane | 16 |
| No early return when no agent is left | 14 |
| C2: rate-limit file not read again | 6, 11 |
| C2: saved although reading failed | 6 |
| W1: an exit is not kept | 12 |
| W1: an exit is kept only as the review proposed | 12 |
| W2: 15 s limit | 3 |
| W3: no `eval` | 1 (trailing `;`, `#` and `&`) |
| W4: idle wait ignores an exit | 5 |
| W4: "sending prompt anyway" for an exited agent | 13 |
| W5: the old error text | 12 |
| W7: tracked line stored in the manifest | 7 |
| No 2 s wait before the first prompt | 10 |
| No check right before each prompt | 11 |
| `unknown` treated as a failure | 9 |
| `--assign` skip removed | 14 |
| `resume` skip removed | 17 |
| JSON exit code lost | 7 |
| Earlier report not cleared | 1 |
| Closed pane not recognised | 1 |

- **Existing tests, both versions, same results:**

| Tests | Current code | New code |
|---|---|---|
| 578 in `internal/cli` (`-short`; spawn, assign, resume, launch, pane, send, respawn, status, hooks, monitor and similar names) | 572 pass, 4 fail, 2 skip | the same |
| `internal/tmux -short` | 116 pass, 1 fails | the same, plus the 2 new tests |
| `internal/resilience`, `internal/output`, `internal/ratelimit` (`-short`) | all pass | all pass |
| 12 integration tests of Behavior 0 | 10 pass, 2 fail | the same with Behavior 0; 4 more fail without it |

  The four `internal/cli` failures are `TestClosure_CodexToldOnceAcrossHookAndNudge`,
  `TestClosure_CodexHookNotRunStillNudged`, `TestRespawnWithPaneFilter` and
  `TestRunSessionMonitorLoop_OrganicDeathHUPSurvivor`. The one in `internal/tmux` is
  `TestListClientActivity_RealClient`. All fail in this environment on the current code too.
- `-race`: tests 3 to 7, 10 to 13, 15 and 18 pass with no race reported.
- Not run: `tests/e2e/ollama_test.go` (needs `OLLAMA_E2E`; it compiles), the other e2e suites,
  `internal/robot`, `internal/serve`, the CI job, macOS, fish, tmux versions other than 3.5a, the
  user's own zsh setup with the final diffs (the review tried `eval` there), and real Claude or
  Codex starting under the new launch line.

## Rollout and verification
1. `go build ./cmd/ntm`, `go vet ./internal/cli ./internal/tmux ./internal/output ./tests/...`, `gofmt -l internal tests`.
2. The 18 tests, then
   `go test -short -timeout 30m ./internal/cli ./internal/tmux ./internal/output ./internal/resilience`
   in the environment above. Without `-timeout`, `internal/cli` can pass Go's 10-minute limit.
   Do not run `internal/serve`.
3. The opt-in integration command from Behavior 0.
4. `.github/workflows/ci.yml:135` runs `./...` with `-race` and no `-timeout`, so each package has
   10 minutes. The new closure tests add 3 to 5 minutes to `internal/cli`. Check that job's time
   for `internal/cli` before merging, and add a `-timeout` there if it is close.
5. Add to `CHANGELOG.md` under `[Unreleased]`, `### Bug Fixes`:
   > **`ntm spawn` no longer types prompts into the shell an exited agent leaves behind (bd-405pc).** Spawn waits until each agent has stayed up for 2 seconds, and checks again before each prompt, including `--assign` init prompts and work. Panes report `running`, `exited` or `unknown` in `--json`. If any agent exited, spawn and `resume --spawn` exit with code 1, post-spawn hooks get `NTM_SPAWN_SUCCESS=false`, and webhooks get `agent.error` instead of `agent.started`.
6. Manual check with the new binary, in a throwaway session on a private `TMUX_TMPDIR` and with
   `NTM_DISABLE_INTERNAL_MONITOR=1`: set `codex = "codex --no-such-flag"`, spawn one Codex and one
   Claude, and confirm that Codex's pane shows only its own error, Claude gets its prompt, and
   `echo $?` prints 1. Then spawn with the normal config and confirm it prints 0.
7. Check that no process matching `internal-monitor <test session>` is left.
8. Install as usual. Sessions already running are unaffected; there is no stored data to migrate.
   To undo, revert the commit: the `@ntm_launch` option is ignored by older versions.
9. Close bd-405pc after step 6.

## How each review finding was resolved
The review numbers its tests as the first version of this plan did. Its tests 5, 9, 10, 11 are 7, 11, 14, 17 here.

| Finding | Resolved in |
|---|---|
| C1 `--assign` types into an exited agent's shell | Design 1 and 4; `checkLaunches`, `hasExited` and `skip` in the `spawn.go` diff; `SkipPane` in `assign.go`; tests 14 to 16 |
| C2 Recorded rate limits are erased | Design 4; `recordCodexSuccesses`; tests 6 and 11 |
| C3 Existing integration tests break | Behavior 0; rollout step 3 |
| W1 An exit is forgotten after a relaunch | Design 1; `launchState`; "Known limits"; test 12 |
| W2 15 s is too short | Design 3; `agentLaunchTimeout`; tests 3 and 4, and the property |
| W3 `eval` instead of trimming | Design 1; `TrackLaunch`; test 1; the `#` limit is gone |
| W4 An exit during the idle wait holds spawn | Design 3; `waitForPaneAgentIdle`; tests 5 and 13 |
| W5 The error text looks like another agent's failure | Design 4; `errAgentExited`; tests 11, 12 and 17 |
| W6 Test time limit; slow test | Rollout steps 2 and 4; "Evidence", on timing |
| W7 Test gaps | Tests 5, 6, 12, 13, 15 and 16; `--json` in test 17; manifest check in test 7 |
| W8 Statements to correct | "Known limits" (Ctrl-Z); the comment on `TrackLaunch` |

**Where this plan goes further than the review's advice, or differs from it**
- **W1**: the review keeps a pane as withheld only when the first wait or the final check sees the
  exit. An agent that is denied at a later check and then relaunched would still end as `running`.
  Built that way, test 12 fails: only one of its two exited agents is named. So every read goes
  through `launchState`.
- **C1**: checking when the panes are collected leaves gaps while init prompts and work are being
  sent, because each send takes about 1.5 s. Without the check before each init send, or before
  each work send, test 15 fails.
- **W4**: with the review's edit alone, spawn still prints "sending prompt anyway" for an agent that
  has exited. Test 13 fails without the extra condition.
- **W5**: the new text avoids only the one pattern the review names. See "Known limits".
- **W6**: the review guessed that its slowest test (7 here) waits 30 s for an agent type the parser
  doesn't know. It does not: the stand-in screens read as idle, and the test takes about 7 s. The
  runs of 40 s and more came while the disk that holds the test folders was stalled: a probe that
  saved a small file there saw single saves take up to 16 s in the same minutes. No stand-in was
  changed for this.
- **Tests**: the cases the review suggests for its test 10 are separate tests (15 and 16) here,
  because they need other agents and another session.

## Decisions made without the user
The command asks for buy-in at each step. This ran unattended, so these were decided from the brief.

**Confirmed by the user on 2026-12-31:** item 1 (exit code 1 if any agent exits) and item 5
(separate issues: bd-ku9ur for `ntm add`, bd-m4rog for `--robot-spawn`). Items 2 to 4 were
described to the user, who was not asked about them separately.

**Please confirm**
1. Exit code 1 when **any** agent exits, not only when all do. Scripts with `set -e` will stop on a partial failure.
2. Every spawn takes about 2 s longer.
3. The launch line in each pane shows two extra `tmux set-option` commands, and the agent command inside `eval '...'`.
4. The webhook for an exited agent is `agent.error`, not just a missing `agent.started`.
5. `ntm add` and `--robot-spawn` keep the bug until their own issues are done.

**Decided, low risk**
- Status words are `running`, `exited`, `unknown`. The old comment on the field listed `idle, working, error`, but nothing set it.
- `resume --spawn` is included, to avoid losing handoffs.
- An `unknown` agent does not change the exit code.
- Decided while amending: a pane that never reports is waited for 30 s, not 15 s; an agent that is relaunched after its prompts were withheld counts as exited; a rate-limit file that can't be read is left alone.
- Bead steps and `silmari-oracle sync` were skipped, as the brief forbids changing issues or syncing.

### Suggested issues (not created)
- `ntm spawn --assign --json` collects assignment errors in a field tagged `json:"-"`
  (`internal/cli/assign.go:871`), so they are never printed.
- `resume --spawn --json` prints spawn's text lines on stdout before its JSON.
- `TestRESTSessionsWithLiveTmux` and `TestRESTFullSessionFlow` fail on the current code.

## References
- Issue: bd-405pc
- Research: `thoughts/searchable/shared/research/2026-12-31-06-26-bd-405pc-startup-prompts-after-failed-agent-launch.md`
- Review: `thoughts/searchable/shared/plans/2026-12-31-07-05-bd-405pc-tdd-withhold-prompts-from-exited-agents-REVIEW.md`
- Related plan: `thoughts/searchable/shared/plans/2026-12-30-13-52-tdd-codex-default-command-removed-option.md`

## Implementation record (2026-12-31)
- Built in the plan's order on `main` at `70cbb828`, not committed. The code and tests are the plan's
  text: every diff above reverse-applies with no fuzz. No code differs from the plan.
- `resume --spawn` and older panes: see the note under Design 1. No code change was needed.
- Red: tests 7 to 18 failed on the old code with the listed messages; tests 1 to 6 did not compile.
  Test 17 also failed between Behaviors 2 and 4, as Behavior 4 predicts.
- Green: all 18 pass, three rounds, and once with `-race` with no race reported.
- `internal/cli -short`: 1,886 passed before and 1,903 after. Seven tests fail on both versions: the
  four under "Evidence", and `TestUpgradeAssetNamingContract`,
  `TestCaptureOrphanProcessSnapshot_RealCgroupMemoryPeak` and
  `TestExtractTarGz_PreservesLowerPermBitsThroughMask`.
  `TestClosure_MonitorRestartDoesNotRepeat` failed once, on the old code only, and passes alone on both.
- `internal/tmux`, `output`, `resilience` and `robot` (`-short`), and the Behavior 0 integration tests:
  the same results on both versions, apart from the two new tmux tests.
- Manual run in zsh with a private HOME: the installed `claude` and `codex`, each with
  `--no-such-flag`, showed only their own error, were reported `exited`, and spawn exited 1. A
  stand-in that stays up got its prompt, and spawn exited 0. The audit fields and the skipped
  `agent_spawn` event, which no new test covers, were right.
