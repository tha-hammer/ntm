---
date: 2026-12-31T06:26:01-05:00
researcher: Claude (research subagent)
git_commit: 70cbb828df3b10af5049df927a2ad43e6f2deb51
branch: main
repository: ntm
topic: "bd-405pc: spawn types the startup prompt into a bare shell when an agent exits at launch, and reports success"
tags: [research, codebase, spawn, add, robot-spawn, restart, resilience, idle-nudge, readiness]
status: complete
last_updated: 2026-12-31
last_updated_by: Claude (research subagent)
---

# Research: what ntm does when an agent fails to start (bd-405pc)

**Date**: 2026-12-31 06:26 EST
**Git Commit**: 70cbb828df3b10af5049df927a2ad43e6f2deb51 (main, pushed per the brief)
**Repository**: ntm (github.com/tha-hammer/ntm). Line links: https://github.com/tha-hammer/ntm/blob/70cbb828df3b10af5049df927a2ad43e6f2deb51/

## Research Question
`bd show bd-405pc`: when an agent exits at launch, `ntm spawn` still types the startup prompt into the bare shell left in the pane and reports success. Document how every launch path sends messages, what can tell an agent from a shell, how success is reported, what happens to the pane afterwards, and what the tests cover.

Method: code reading, plus one check of a tmux format variable on a private tmux socket (tmux 3.5a). Nothing was spawned end to end. No Go tests were run. No subagents were used.

## Summary
- On `ntm spawn`, no send between the launch keys and the end of spawn checks that an agent process exists. The one wait that looks at the pane (`waitForPaneAgentIdle`, user prompt only, not staggered) reads screen text, and sends anyway after 30 s.
- The launch is typed into a shell as `cd <dir> && <cmd>`. The only error seen is a failing tmux call, so an agent that exits is counted as launched: exit code 0, `created: true` in JSON, `NTM_SPAWN_SUCCESS=true` for post-spawn hooks, audit `success`, and an "Agent started" event.
- The spawn JSON has a `status` field per pane that spawn never sets. The pane's `type` comes from tmux pane options and the title, which stay after the agent exits.
- `tmux.PaneAgentProcess` has one active decision-making caller outside pane parsing: the idle nudge. It recognizes claude, codex, gemini, cursor, windsurf, aider and ollama; it has no case for antigravity (`agy`) or opencode.
- Among launch and relaunch paths, `--robot-restart-pane` / `ntm respawn` and smart restart hold the user prompt back when a readiness gate fails. Both gates combine screen text with a live-child-process check. (Gemini setup also skips its `/model` keys when its own wait fails.)
- The default monitor's crash path has a guard that skips panes classed "active". tmux 3.5a returns an empty `#{pane_last_activity}`, which ntm reads as "now", so a dead pane whose screen matches no idle prompt is classed active (derived from code plus the tmux check; not run end to end).

## Detailed Findings

### 1. `ntm spawn`: what is typed into a pane, in order

Entry: `spawnSessionLogic` (`internal/cli/spawn.go:1552`). Per agent, in one loop:

1. The command is built as `AGENT_NAME=... <spawn env> <template>` then wrapped by `tmux.BuildPaneCommand` into `cd <dir> && <cmd>` (`internal/tmux/session.go:1360`).
2. The Claude/Codex Stop hook file is written (`internal/cli/spawn.go:2355`).
3. The launch is typed: `tmux.SendKeys(pane.ID, cmd, true)` (`internal/cli/spawn.go:2357`). `SendKeys` is `send-keys -l`, a delay, then `Enter` (`internal/tmux/session.go:927`).
4. One goroutine per pane (`internal/cli/spawn.go:2383`) then does the following. The delays are relative to the previous step.

| # | Message | Condition | Delay before | Checked before sending | Where |
|---|---|---|---|---|---|
| 0 | Gemini `/model`, Down, Enter | Gemini and `AutoSelectProModel` | waits for a Gemini prompt | screen text (`WaitForReady`); on failure warns and goes on to the next steps | `spawn.go:2397`, `internal/gemini/setup.go:70`, `:88`, `:158` |
| 1 | `register with agent mail. use <name> for your name` | pane has an Agent Mail name | 150 ms | nothing | `spawn.go:2413-2415` |
| 2 | CASS context | context found and no prompt for the pane | 500 ms | nothing | `spawn.go:2425-2426` |
| 3 | Recovery context | recovery enabled and non-empty | 300 ms | nothing | `spawn.go:2440-2441` |
| 4 | User / marching-orders / default prompt, with CASS prefixed if step 2 did not run | pane has a prompt | staggered: `promptDelay` sleep | nothing | `spawn.go:2468`, `:2483` |
| 4 | same | not staggered | polls every 200 ms, up to 30 s | screen text `idle`; on timeout warns (text mode only) and sends | `spawn.go:2478`, `:4709` |

Each prompt goes through `sendPromptWithDoubleEnterForAgent` (`internal/cli/send.go:3276`): text, 1 s, Enter, 500 ms, Enter (`internal/tmux/session.go:1279`). In a bare shell the first Enter submits the text as a shell command.

Persona system prompts are not typed. They are written to a file and passed to the command template as `SystemPromptFile`.

After all goroutines finish (`waitForSpawnSetupCompletion`, `spawn.go:2640`, `:3019`), only with `--assign`:

| # | Message | Delay / wait | Check | Where |
|---|---|---|---|---|
| 5 | `--init-prompt` (optional `You are agent ...` preamble) | `waitForAgentsReady`: 2 s poll, `--ready-timeout` default 60 s (`spawn.go:1456`); runs on even if it times out | only panes whose screen reads `idle` | `spawn.go:2801`, `:2812`, `:4605`, `:4643` |
| 6 | Work assignment prompt | none added | panes whose screen reads `idle`; no process check | `spawn.go:2823`, `:4726`, `internal/cli/assign.go:1618`, `:2653` |

`ntm resume --spawn` calls `spawnSessionLogic` with hooks off, sleeps 500 ms, then types the handoff context into every non-user pane with no check (`internal/cli/resume.go:316`, `:352`, `:371`).

### 2. Other launch and relaunch paths

| Path | How it launches | What it types after | Gate | Where |
|---|---|---|---|---|
| `ntm add` | `tmux.SendKeys` | Gemini setup; CASS (500 ms); `--prompt` (200 ms). No bootstrap or recovery prompt | none for CASS and prompt | `internal/cli/add.go:754`, `:795-796`, `:805-806` |
| `--robot-spawn` and REST spawn | `launchAgent` | only with `--spawn-assign-work`: one work prompt per agent | none. `--spawn-wait` sets `ready` but the prompt is sent whether or not it is true | `internal/robot/spawn.go:779`, `:696-701`, `:992`, `:1195-1207`, `:1442` |
| `ntm respawn`, `--robot-restart-pane` | `respawn-pane -k`, 750 ms, type command | optional `--restart-prompt` / bead prompt | 15 s ready gate; agent panes that fail get no prompt and the run reports failure | `internal/robot/restart_pane.go:164`, `:210`, `:225`, `:259`, `:364` |
| `--robot-smart-restart` | exit, confirm shell, type alias | optional prompt | ready gate, at least 10 s; on failure returns an error before the prompt | `internal/robot/smart_restart.go:586`, `:612`, `:631` |
| robot health hard restart | type command | nothing | waits 2 s, then `isAgentRunning` on screen text | `internal/robot/health.go:1841`, `:1902`, `:1922` |
| resilience monitor relaunch | retypes the stored launch command after `RestartDelaySeconds` (30) | nothing: no bootstrap, context or prompt | PID guard before typing, only if a shell PID was registered; monitor-from-manifest registers 0 | `internal/resilience/monitor.go:781`, `internal/cli/monitor.go:147` |
| `ntm rotate` (auth restart) | `WaitForShellPrompt` (10 s, regex `$`, `%`, `>`), type command | nothing | none after launch | `internal/auth/restart.go:80-97`, `:133`, `:183` |
| session resume / restore | `SendKeysForAgent` | `--prompt` to non-user panes after 750 ms | none | `internal/session/restore.go:285`, `:439`, `internal/cli/session_persist.go:887-906` |
| checkpoint restore | `respawn-pane` into the command | saved scrollback via `SendBuffer` | relaunch waits up to 2 s for the expected pane command, 3 tries | `internal/checkpoint/restore.go:381`, `:677` |
| controller | `tmux.SendKeys` | controller prompt after 2 s | none | `internal/cli/controller.go:343`, `:360` |

Context rotation: `internal/context/rotation.go` has `SpawnAgent` (`:182`, launch at `:207`) and sends a handoff prompt to the new pane 3 s later with no check (`:734-739`). `NewRotator`, `NewCompactionTrigger` and `swarm.NewAutoRespawner` are called only from tests at this commit (closure mapper and text search). The swarm `PromptInjector` waits up to 30 s for an idle screen and proceeds on failure (`internal/swarm/prompt_injector.go:294`).

`ntm add` does not write to the spawn manifest, so added panes are not registered with the manifest-driven monitor (`internal/cli/idle_nudge.go` comment on `nudgeTargets`). `--robot-spawn` starts a monitor only when `shouldStartRobotSessionMonitor` allows it (off by default per the code comment).

### 3. Telling an agent from a shell

| Function | How it decides | Callers | Timeout | Per agent type |
|---|---|---|---|---|
| `tmux.PaneAgentProcess` (`internal/tmux/session.go:1761`) | pane command name; for `bun node npx deno python python3 sh bash zsh`, walks argv of the process tree, depth 4 | `parsePaneFromParts` fallback (`session.go:1750`, only when title says user); idle nudge (`internal/cli/idle_nudge.go:312`) | instant | `detectAgentFromCommand` (`session.go:153`): no antigravity or opencode case |
| `waitForAgentsReady` (`internal/cli/spawn.go:4605`) | `determineAgentState` on captured screen for panes typed as agents | `--assign` only | `--ready-timeout`, 2 s poll | by parser type |
| `waitForPaneAgentIdle` (`spawn.go:4709`) | same classifier, one pane | spawn user prompt, not staggered | 30 s, 200 ms poll | same |
| `determineAgentState` (`internal/cli/assign.go:1211`) | `agent` parser idle/working plus `robot.IsLiveBusy` | the above and assignment | n/a | idle patterns per type (`internal/agent/parser.go:348`) |
| `waitForAgentsReady` / `isAgentReady` (`internal/robot/spawn.go:992`, `:1040`) | substrings (includes `ready`, `context left`) and prompt glyph regexes, shell `$`/`%` lines included (`spawn.go:30-38`); type ignored | `--spawn-wait`; inside the restart gate | `--spawn-timeout` 30 s, 500 ms poll | none |
| `waitForPaneAgentReady` (`internal/robot/restart_pane.go:364`) | `isAgentReady` and `process.HasChildAlive(shellPID)`; skips process check if PID unknown | restart-pane, smart restart | 15 s / 10 s or more | none |
| `confirmShellReturned` (`internal/robot/smart_restart.go:680`) | child process dead; screen glyphs only if PID unknown | smart restart exit step | 12 s | none |
| `process.HasChildAlive` (`internal/process/liveness.go:135`) | any live direct child of the pane shell | health check, restart gates, monitor PID guard | instant | none |
| `gemini.WaitForReady` (`internal/gemini/setup.go:88`) | Gemini prompt text | Gemini post-spawn setup | configured | Gemini only |
| `codex.Preflight` | screen text | `ntm codex`, `send --codex-goal`, not spawn (from the 2026-12-30 research; not re-checked) | | Codex |

Screen classifiers on a bare shell (derived from the patterns, not executed):
- Claude's idle patterns include a trailing `❯` or `>` (`internal/agent/patterns.go:72-83`), and an empty capture counts as idle (`parser.go:362`). A shell prompt ending in those glyphs matches.
- Codex's idle patterns include a trailing `>` and a line starting with `›` (`patterns.go:208-213`). A plain `$` or `%` prompt matches neither.

### 4. How spawn reports success or failure

- A per-pane failure exists only for tmux or command-building errors. Each returns at once through `outputError`, which abandons the remaining agents (for example `spawn.go:2357-2358`).
- Send errors for startup prompts are warnings. The bootstrap, stagger-timeout and most related warnings are suppressed or printed only in text mode; none changes the result.
- Text mode returns `nil` (exit 0). JSON mode returns `output.PrintJSON(spawnResponse)` (`spawn.go:2847`); errors print `{"error": ...}` and exit 1 (`cmd/ntm/main.go`).
- `SpawnResponse.Created` is hard-coded `true`. `PaneResponse` has `type`, `command` and an unused `status` field (`internal/output/schema.go:67-88`). `command` is the pane's current command, so a dead pane would show the shell's name there.
- `AgentMail` status reports registration done by ntm, not by the agent.
- Audit `success` is `err == nil` (`spawn.go:1639`). `WebhookAgentStarted` is emitted for every launched pane (`spawn.go:2694`). Codex launches call `RecordSuccess("openai")` right after typing.
- Post-spawn hooks run only in text mode (JSON returns first) with `NTM_SPAWN_SUCCESS=true` (`spawn.go:2873-2893`).
- `--assign` errors in JSON are appended to `assign.errors`; in text mode they are warnings.
- `--robot-spawn`: `SpawnedAgent` has `ready` and `error` (`internal/robot/spawn.go:106-115`), so a tmux-level launch error is representable per agent. A search for assignments to `output.Success` in `spawn.go` found none after `NewRobotResponse(true)`, and `PrintSpawn` returns no error for an unready agent.
- `ntm add`: `AddResponse` lists `total_added` and `new_panes`; no status field is set.
- Restart-pane can represent a launch failure: `failed[]`, `agent_relaunched`, `process_alive`, `success:false` (`restart_pane.go:42-60`).

### 5. The pane after a failed launch

**Resilience monitor.** `ntm spawn` saves a manifest and starts a detached monitor by default (`spawn.go:2558`, `:2578`), checking every 10 s. Defaults: `auto_restart=false`, `max_restarts=3`, `restart_delay_seconds=30`, `crash_threshold=3` (`internal/config/config.go:525-531`).

1. `health.CheckSession` calls `checkAgent` per pane. A shell with no live child gives `ProcessExited`, then `StatusError` (`internal/health/health.go:622-630`, `:661-672`).
2. `checkHealth` then skips the crash handler if activity is `active` (`internal/resilience/monitor.go:312`, the "IsWorking guard").
3. `detectActivity` returns `idle` if an idle prompt is on screen, else `active` for under 5 minutes of inactivity (`health.go:577-610`). Generic shell prompts are excluded for known agent types (`internal/status/patterns.go:113`).
4. `GetPanesWithActivityContext` asks for `#{pane_last_activity}` (`internal/tmux/session.go:1649`). On tmux 3.5a this is empty, and an empty value becomes `now`. So inactivity never accumulates, and a `$`/`%` shell stays `active`. With a `❯` or `>` prompt the pane may read `idle` instead (by agent type).
5. If the guard passes: with the shell PID dead-child verdict, the crash is handled at once. With auto-restart off: a crash event, a notification, and a tmux message `Agent crashed (pane N). Run: ntm respawn ...` (`monitor.go:771-776`). With it on: up to 3 retypes of the same command, 30 s apart, with no prompts.

**Idle nudge.** Runs in the same monitor. It types only when the Agent Mail registry names the pane, the type is Claude or Codex, there is unannounced mail, `PaneAgentProcess` matches the type, the screen is idle and no person is typing (`idle_nudge.go:136-190`, `:312`). In a bare shell it logs once and types nothing (`:152`).

**Hooks.** The Stop hook (`ntm agent-hook stop`) is run by the agent, so it does not run if the agent never started. Its file is still written before launch. Pre-spawn hooks run before launch. Post-spawn hooks do not receive launch outcome.

## Test coverage

Found by searching test files; no tests were run.

| Path | Tests found |
|---|---|
| `PaneAgentProcess` | `internal/tmux/detect_agent_test.go:52`, `:80` |
| `spawnSessionLogic` with stand-in agents | `internal/cli/spawn_test.go`, `lifecycle_test.go`, `send_test.go`, others; stand-ins stay running (`cat`, `sleep 300`) |
| Stop hook / Codex approval across spawn, add, robot spawn | `internal/cli/agent_hook_test.go:2313` and neighbors |
| Bootstrap prompt text arriving | only `e2e/attention_journey_test.go:285` (build tag `e2e`) |
| `determineAgentState` | `internal/cli/assign_test.go` |
| `collectReadyAgentPanes` | `internal/cli/cli_helpers_extra_test.go:111` |
| robot `isAgentReady` | `internal/robot/spawn_test.go:511` |
| monitor health / crash / restart | `internal/resilience/monitor_test.go:281`, `:645`, `:1209`, `:1274` |
| idle nudge, including not-live panes | `internal/cli/idle_nudge_test.go` |
| restart command, restart prompts | `internal/robot/restart_pane_test.go` |
| shell-return confirmation, smart restart | `internal/robot/smart_restart_test.go` |
| auth restart | `internal/auth/restart_test.go` |
| Gemini ready patterns | `internal/gemini/setup_test.go:28` |

No test found for: an agent that exits at launch on spawn, add or robot spawn; ordering or gating of the bootstrap, CASS, recovery or user prompts; `waitForPaneAgentIdle`; CLI `waitForAgentsReady`; `sendInitPromptToReadyAgents`; `runAssignmentPhase`; `waitForPaneAgentReady`; health hard restart; `spawnWithHandoff`; `gemini.PostSpawnSetup`; `NTM_SPAWN_SUCCESS`; a monitor check driven by a real empty `pane_last_activity`.

## Checks on the issue text
- "sends the bootstrap prompt 150 ms after the launch command with no check": matches (`spawn.go:2413-2415`). The 150 ms is a sleep inside a goroutine started after the launch call returns.
- "`tmux.PaneAgentProcess` can tell a shell from an agent": true for the seven types it names; an antigravity or opencode agent reads as `user` unless the process command or argv contains one of those names.
- Line numbers in the brief (2357, 2411-2418, 1761) match this commit.

## Code References
- `internal/cli/spawn.go:1552` - `spawnSessionLogic`
- `internal/cli/spawn.go:2357` - launch `SendKeys`
- `internal/cli/spawn.go:2383` - per-pane prompt goroutine
- `internal/cli/spawn.go:4605` - `waitForAgentsReady`
- `internal/cli/spawn.go:4709` - `waitForPaneAgentIdle`
- `internal/tmux/session.go:1761` - `PaneAgentProcess`
- `internal/robot/spawn.go:779` - `launchAgent`
- `internal/robot/restart_pane.go:364` - `waitForPaneAgentReady`
- `internal/resilience/monitor.go:312` - `checkHealth`
- `internal/resilience/monitor.go:781` - `restartAgent`
- `internal/health/health.go:622` - `detectProcessStatusForAgent`
- `internal/cli/idle_nudge.go:136` - `nudge`

## Workflow Closure Map

Behavior: a launch is typed, startup prompts follow, and spawn returns a result.

| Depth | Node | Label | Edge to next | Error behavior | Exact-edge test |
|---|---|---|---|---|---|
| 0 | `cfg.Agents.*` template | production | rendered and wrapped (`spawn.go:2355-2357`) | error aborts spawn | template tests |
| 1 | `spawnSessionLogic` (CLI `newSpawnCmd`, `resume --spawn`) | production-called | `tmux.SendKeys` into a shell; process boundary | tmux error only | stand-in spawn tests |
| 2 | pane shell and agent process | external | goroutine, sleeps; drained by `waitForSpawnSetupCompletion` | agent exit not observed | e2e only for bootstrap |
| 3 | `sendPromptWithDoubleEnterForAgent` | production-called | returns, then pane list read (`tmux.GetPanes`) | warnings only | none for gating |
| 4 | `output.SpawnResponse` | observable | | no launch status | spawn JSON tests |

Context across edges: `AGENT_NAME` and spawn-order env vars, working directory, Agent Mail name. No node is added or changed, so there is no `highest_new_connector`.

Negative evidence: no test writes `SpawnResponse` to stand in for a launch; no scheduler or hook between nodes 2 and 3 observes process state. The closure mapper's labels are in "Verification" below.

### ClosureMap (structured — derive() input)

```json
{
  "behavior": "ntm spawn delivers startup prompts to a running agent and reports whether each pane's agent started",
  "git_commit": "70cbb828df3b10af5049df927a2ad43e6f2deb51",
  "repo": "/home/maceo/Dev/ntm",
  "nodes": [
    {"id":"GenerateAgentCommand","module":"internal/config","is_entrypoint":false,"adds_or_changes":false,"read_path":null,"seedable_store":"AgentConfig"},
    {"id":"spawnSessionLogic","module":"internal/cli","is_entrypoint":true,"adds_or_changes":false,"read_path":null,"seedable_store":null},
    {"id":"SendKeys","module":"internal/tmux","is_entrypoint":false,"adds_or_changes":false,"read_path":null,"seedable_store":null},
    {"id":"sendPromptWithDoubleEnterForAgent","module":"internal/cli","is_entrypoint":false,"adds_or_changes":false,"read_path":null,"seedable_store":null},
    {"id":"SpawnResponse","module":"internal/output","is_entrypoint":false,"adds_or_changes":false,"read_path":"GetPanes","seedable_store":null}
  ],
  "edges": [
    {"is_async":false,"cross_boundary":true,"driver":null},
    {"is_async":false,"cross_boundary":true,"driver":null},
    {"is_async":true,"cross_boundary":false,"driver":"waitForSpawnSetupCompletion"},
    {"is_async":false,"cross_boundary":true,"driver":null}
  ]
}
```

### Closure adapter (staged proposal)
Staged beside this document as `2026-12-31-06-26-bd-405pc-startup-prompts-after-failed-agent-launch.closure-adapter.py`. Not wired into the repo, not run.

## Verification
- `verify-citations.ts` (structure only) returned `verified` for all 32 symbol citations submitted; behaviour claims were checked by reading code. Its Go run was `partial` (imports unsupported).
- `closure-map.ts` over the relevant files: `spawnSessionLogic`, `sendPromptWithDoubleEnterForAgent`, `PaneAgentProcess`, `waitForPaneAgentIdle`, `waitForAgentsReady`, `waitForPaneAgentReady`, `waitForSpawnSetupCompletion` are `production-called`; `NewRotator`, `NewCompactionTrigger`, `NewAutoRespawner` are `test-only`.
- Line links were not converted one by one; prefix any path with the permalink base at the top.

## Historical Context (from thoughts/)
- `thoughts/shared/research/2026-12-30-13-50-codex-default-command-and-bootstrap-prompt.md` - the incident trigger and the same unchecked bootstrap send; measured a rejected Codex launch exiting in about 40 ms.
- `thoughts/shared/plans/2026-12-30-13-52-tdd-codex-default-command-removed-option.md` - "Second symptom" section that split off bd-405pc.

## Related Research
- `thoughts/shared/research/2026-11-06-09-56-agent-messaging-push-stop-hooks-agent-mail.md` (not re-read for this work)

## Open Questions
- What `#{pane_last_activity}` returns on other tmux versions in use.
- What the user's shell prompt looks like to the screen classifiers (it decides between `idle` and `active`).
- Whether a monitor was running for the incident session, and what it logged (live state was not inspected).
- Where `SpawnResponse` consumers outside this repo read pane status.

## Unverified
- Nothing was reproduced end to end. The bare-shell classifier results and the monitor guard outcome come from reading patterns and code.
- Short paths in tables (for example `spawn.go:2397`) mean the file named in that section.
- Test-coverage "none found" rests on name searches; a test could exercise a function indirectly.
