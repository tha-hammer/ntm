## Plan Review Report: bd-019oo timeout and duplicate identities

Reviewed against source at a107a9b3 by the plan's author (no separate reviewer or nested subagents, so this is not an independent read). Re-opened: `client.go`, `errors.go`, `tools.go`, `cli/spawn.go`, `cli/add.go`, `robot/spawn.go`, server `app.py`.

### Review Summary

| Category | Status | Issues |
|----------|--------|--------|
| Contracts | warning | 2 |
| Interfaces | ok | 0 (one exported test seam, no signature changes) |
| Promises | warning | 1 |
| Data Models | ok | 0 (in-memory set only, nothing persisted) |
| APIs | ok | 0 (no request or response change) |
| Workflow Closure | ok | 1 note |
| Test-Spec Quality | warning | 2 |

### Confirmed against source

- Two callers of `CreateAgentIdentity` (`cli/spawn.go:3323`, `robot/spawn.go:915`).
- Three callers of `registerSpawnedAgents` inside spawn plus `resolvePaneAgentMailName`; `add.go:711` has one pass; robot has one attempt per pane.
- `launchedAgents` carries the same `pane.ID` as the pre-launch call (`cli/spawn.go:2518-2521`), so the key matches.
- `postToolCall` (`client.go:438`) returns `ErrTimeout` when the request context expired; `callToolWithBusyRetry` can return the bare context error during backoff. The guard covers both.
- No existing test depends on the 3s create limit (none of the three test files mentioning the tool sleeps or hangs in it). The one `WithTimeout` client is in a live test.

### Findings

1. **Contracts (warning): "a refused create saved nothing" is false.** The server inserts the agent row before it commits the archive (`app.py:5478-5491`). If that commit raises (for example the archive's index-lock error), the client gets an ordinary tool error, and the later pass creates a second identity. The guard cannot tell this apart from a validation refusal. Amendment: correct the test comment and the Desired End State wording; add to Known gaps.
2. **Contracts (note): the guard is slightly wider than "ntm timed out".** `mapJSONRPCError` (`errors.go`) maps a server JSON-RPC message containing "timeout" or "timed out" to `ErrTimeout`. Those are also outcome-unknown, so not retrying is right. Amendment: state it.
3. **Promises (warning): duplicates are prevented only for timeouts.** Busy re-sends, a dropped connection, and finding 1 remain. Amendment: say so in the Overview, not only at the end.
4. **Test quality (warning): the hanging handler relies on the server noticing the client disconnect.** If it does not, `server.Close` blocks and the test hangs instead of failing. Amendment: add a release channel closed by a cleanup that runs before `server.Close`.
5. **Test quality (warning): the plan must not present unrun results.** Only Behavior 1's red run was executed (on a scratch copy). Behavior 1 green and all of Behavior 2 were not compiled or run. Amendment: mark them.
6. **Workflow closure (note)**: the closure test calls the two functions spawn calls, not `spawnSessionLogic`. Acceptable: the state is package-level, so there is no wiring at the call sites to get wrong. The test depends on no infrastructure, so it cannot skip.
7. **Line references**: the duplicate non-JSON pass is `spawn.go:2912-2926` (plan said 2909); the reuse block is `3294-3312`.

### Critical Issues

None.

### Approval Status

- [ ] Ready for Implementation
- [x] Needs Minor Revision
- [ ] Needs Major Revision

Beads steps of the review command (new tracking issue, `bd dolt push/pull`) were skipped: the brief forbids both.
