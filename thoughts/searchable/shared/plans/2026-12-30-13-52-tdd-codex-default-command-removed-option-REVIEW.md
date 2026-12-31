## Plan Review Report: 2026-12-30-13-52-tdd-codex-default-command-removed-option.md

Sources reopened and commands re-run; the review did not rely on the plan's claims.

### Review Summary
| Category | Status | Issues |
|---|---|---|
| Contracts | ok | 0 |
| Interfaces | ok (no signature changes) | 0 |
| Promises | warning | 1 |
| Data Models | critical | 1 |
| APIs | not applicable (no API changes) | 0 |
| Workflow Closure | warning | 1 |
| Test-Spec Quality | critical | 1 |

### Confirmed by reopening source
- `templates.go:325` holds the option; `config.go:2589` makes it the default.
- `spawn.go:2066`, `:2285`, `:2357` use and send the configured command.
- `spawn.go:2411-2418` sends the bootstrap prompt after 150 ms with no check.
- The test's expected strings match the renderer (`ShellQuote`, `templates.go:37-45`).

### Critical

**C1 (Data Models / stored state): the plan treats saved manifests as a footnote, and
the research undercounted them.**
- 15 of 58 files in `~/.local/share/ntm/manifests/` contain the option, not 2. The
  earlier listing was cut off by `head`. `silmari-llm-asm.json`, the incident session,
  is one of them (`auto_restart: false`).
- `cli/monitor.go:146-148` registers the saved string and
  `resilience/monitor.go:808-813` replays it. The user's recorded relaunch procedure
  also copies `.agents[].command` from the manifest.
- Impact: after the fix is installed, relaunching from the manifest fails exactly as
  before, and it can look as if the fix did not work.
- Fix: rollout must say to use `ntm respawn` or to delete the option from the command
  before relaunching; correct the research count.

**C2 (Test-Spec Quality): the Property has a name and a domain but no test code.**
- Impact: an implementer can skip it, and the example table alone does not cover
  generated model and effort values.
- Fix: add the `rapid` test in full and include it in the red and green commands.

### Warnings

**W1 (Workflow Closure): the real-binary gate is judged by eye.** A reader can mistake a
different startup error (for example an unreadable config) for a pass. Make the gate a
script that prints PASS only when `stdin is not a terminal` appears and
`unknown configuration field` does not. LEAF stands: the change adds or changes no
connector, and CI cannot depend on an installed codex.

**W2 (Promises): the fix does not reach already-running processes or aliases.** Running
`ntm internal-monitor` processes and `alias cod` in open shells keep the old string.
The plan mentions this only in passing for monitors; keep it beside C1.

### Observed, outside this change (no plan edit beyond listing)
- `internal/context/rotation.go:199-205` appears to send `cfg.Agents.Codex` to a pane
  without rendering the template. Read, not executed. Suggest a separate issue.
- codex-cli 0.180.0 calls `-c model_reasoning_effort` deprecated. Suggest a separate issue.
- `~/.codex/config.toml` failed to parse at 13:48-13:49 and parsed again at 13:50. The
  plan's wording must not claim it is still broken.

### Suggested Plan Amendments
```diff
+ Add TestCodexCommandConfigKeys (rapid) in full; add it to red and green commands
~ Rollout: state 15 of 58 manifests; prefer ntm respawn; strip the option when relaunching by hand
~ Gate: scripted PASS/FAIL
~ config.toml note: past tense, with the recheck command
+ List the two suggested follow-up issues
~ Research: correct the manifest count
```

### Approval Status
- [ ] Ready for Implementation
- [ ] Needs Minor Revision
- [x] **Needs Major Revision** (C1, C2; both are text-only amendments)
