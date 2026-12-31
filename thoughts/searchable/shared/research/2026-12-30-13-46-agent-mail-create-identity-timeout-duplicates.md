---
date: 2026-12-30T13:46:00-05:00
researcher: planning subagent
git_commit: a107a9b3
branch: main
repository: ntm
topic: "bd-019oo: timed-out create_agent_identity calls and duplicate agent identities"
tags: [research, agentmail, spawn]
status: complete
last_updated: 2026-12-30
last_updated_by: planning subagent
---

# Research: timed-out identity creation during spawn (bd-019oo)

Nested subagents were not used; the files are few and were read directly. No closure adapter file was staged (the brief asks for proportionate documents and no extra files).

## Summary

1. The second set of identities (GrayEagle, MagentaGate, SapphireWaterfall) was created by ntm itself. `spawn` registers each pane before launch and then registers the whole session again, twice in non-JSON mode. A pane whose first create failed has no registry entry, so the next pass creates a new identity. **Confirmed.**
2. The server finishes a create after ntm stops waiting. **Confirmed** by the server records and archive commits in the brief.
3. The identity of a timed-out create can be found again only if ntm sends a unique marker. Its token cannot be looked up; a new one can be minted by re-registering the name. **Confirmed from server source**, not against the running server.
4. Why saves take 2-5s: **unconfirmed**.

## How spawn registers panes

All four call sites are inside `spawnSessionLogic` (`internal/cli/spawn.go:1552`).

| Step | Site | Notes |
|---|---|---|
| Before each pane launches | `spawn.go:2259` -> `resolvePaneAgentMailName` (`:3219`) -> `registerSpawnedAgents` with one pane | Serial loop over `opts.Agents` (`:2040`) |
| After launch, JSON mode | `spawn.go:2783` | returns early with the JSON response |
| After launch, non-JSON | `spawn.go:2869` | |
| After post-spawn hooks, non-JSON | `spawn.go:2925` | identical block, runs again |
| `ntm add` | `internal/cli/add.go:711` | one pass only |
| `--robot-spawn` | `internal/robot/spawn.go:790` -> `resolveAgentMailIdentity` (`:900`) | one attempt per pane, no later pass |

Inside `registerSpawnedAgents` (`spawn.go:3235`): a pane already in the registry is reused (`:3297-3311`); otherwise `CreateAgentIdentity` under a 15s context (`:3321-3327`). Only `ErrTransientBusy` is reconciled (`:3331-3358`), by program and model, highest ID. The registry is saved only when it holds at least one agent (`:3401-3407`).

## Client limits

- `internal/agentmail/tools.go:122`: `create_agent_identity` gets 3s per call, up to 3 busy retries.
- `internal/agentmail/client.go:518-544`: only busy errors are retried; a timeout returns at once.
- `internal/agentmail/client.go:27,173`: the HTTP client times out at 10s. `postToolCall` returns `ErrTimeout` only when the request context expired; if the HTTP client's own timer fires first it returns `ErrServerUnavailable`. So a per-call limit of 10s or more would not surface as `ErrTimeout`.

## Incident reconstruction

- Command: `ntm spawn silmari-llm-asm`, started 18:36:03 UTC (audit log), non-JSON.
- Pane-launch pass: panes 1-3 timed out; pane 4 got RubyOtter. The registry's `registered_at` is 18:36:18.41 and RubyOtter's record is 18:36:18.75, so a registry was first saved by pane 4's call.
- Whole-session pass: RubyOtter reused, panes 1-3 created again: GrayEagle :23.80, MagentaGate :25.42, SapphireWaterfall :26.75. `updated_at` is 18:36:28.54.
- Manifest (`~/.local/share/ntm/manifests/silmari-llm-asm.json`): only pane 4's launch command carries `AGENT_NAME`. Panes 1-3 were launched unnamed even though the registry later named them. The later pass does write their per-pane identity files (`spawn.go:3373-3381`).

## Server behaviour (`/home/maceo/Dev/mcp_agent_mail/src/mcp_agent_mail`)

`create_agent_identity` (`app.py:5416-5507`):
- Order: pick name, insert the agent row, set the token, write and commit the profile, answer. The row exists before the slow step.
- Not idempotent: each call makes a new name.
- `name_hint`: in the default "coerce" mode an unavailable hint is silently replaced by a random name (`app.py:3246-3285`), so looking up the hint afterwards could return another agent.
- `task_description`: stored and returned by `resource://agents/{project}` (`app.py:11914-12012`, `_agent_to_dict` `:1756`). A unique marker there would allow exact matching.
- Token: returned only in the create response and written to one breadcrumb file in the project (`app.py:3131`), which holds a single identity. List responses omit it. `recover_identity` needs the token as input (`app.py:5510`).
- `register_agent` with an existing name takes no token and issues a new one (`app.py:5106-5300`, `_get_or_create_agent` `:3315`). It also writes the archive again, so it is as slow as the create.

## Why saves are slow (unconfirmed)

`write_agent_profile` (`storage.py:1154`) calls `_commit`, which queues to `_commit_direct` (`storage.py:1735`). That uses GitPython: `index.add`, then `is_dirty(index=True, working_tree=True)`, then `index.commit`. With 58,228 tracked files and a 13 MB index (figures from the brief), GitPython's in-process index rewrite and tree writing, plus the two working-tree comparisons, are the likely cost. Commits from all projects share one index, so waiting behind other commits and lock back-off can add to it. The 291,012 loose objects are a possible but weaker factor. Nothing was timed or profiled, and the archive was not touched.

## Workflow Closure Map

`ntm spawn` -> `spawnSessionLogic` -> `resolvePaneAgentMailName` / `registerSpawnedAgents` -> `Client.CreateAgentIdentity` -> (HTTP) server saves identity -> session registry -> pane name seen by the user and by hooks.

| Edge | Producer | Consumer | Errors |
|---|---|---|---|
| spawn to registration | `spawn.go:2259,2783,2869,2925` | `spawn.go:3235` | warnings only; spawn never fails |
| registration to client | `spawn.go:3323` | `tools.go:109` | timeout returned at once |
| client to server | `client.go:420` area (`postToolCall`) | `app.py:5416` | server completes after client gives up |
| registration to registry | `spawn.go:3388-3406` | `agentmail/session.go:705` | save failure is a warning |

Tests: no existing test drives `registerSpawnedAgents` or `resolveAgentMailIdentity` against a slow server.

### ClosureMap (structured)

```json
{
  "behavior": "One spawn creates at most one Agent Mail identity for a pane, even when the server answers too late",
  "git_commit": "a107a9b3",
  "repo": "/home/maceo/Dev/ntm",
  "nodes": [
    {"id": "server-agents", "module": "mcp_agent_mail", "is_entrypoint": false, "adds_or_changes": false, "read_path": null, "seedable_store": "Agent Mail server"},
    {"id": "registerSpawnedAgents", "module": "internal/cli", "is_entrypoint": true, "adds_or_changes": true, "read_path": null, "seedable_store": null},
    {"id": "create-calls", "module": "internal/agentmail", "is_entrypoint": false, "adds_or_changes": true, "read_path": "registerSpawnedAgents", "seedable_store": null}
  ],
  "edges": [
    {"is_async": false, "cross_boundary": true, "driver": null},
    {"is_async": false, "cross_boundary": true, "driver": null}
  ]
}
```

## Open questions

- Whether the running server matches the source read here.
- The measured cause of slow saves.
