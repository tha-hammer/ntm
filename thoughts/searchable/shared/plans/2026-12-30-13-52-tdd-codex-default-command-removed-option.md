# Codex default launch command TDD Implementation Plan (bd-dj8tz)

## Overview
ntm's default Codex command passes `-c model_reasoning_summary_format=experimental`.
codex-cli 0.180.0 (installed, first on PATH) exits with
`unknown configuration field`, so every new Codex pane fails. Remove that one option;
keep every other option.

## Current State Analysis
- `internal/config/templates.go:325` is the only source of the option.
- All launch and relaunch paths read `cfg.Agents.Codex`, so this one edit covers them.
- No test asserts the full flag list, which is why nothing failed.
- Research: `thoughts/searchable/shared/research/2026-12-30-13-50-codex-default-command-and-bootstrap-prompt.md`

## Desired End State
- Given no config override, when ntm renders the Codex command, then the invocation is
  `codex --dangerously-bypass-approvals-and-sandbox -m '<model>' -c model_reasoning_effort='<effort>' --search`.
- Given that command, when codex-cli parses it, then configuration is accepted.

## What We're NOT Doing
- No readiness guard before the bootstrap prompt (see "Second symptom").
- No rewrite of `-c model_reasoning_effort` although 0.180.0 calls it deprecated.
- No change to saved manifests, user config, or `~/.codex/config.toml`.
- No compatibility switch by Codex version (repo rule: no shims).

## Testing Strategy
- **Framework**: Go `testing`, with `pgregory.net/rapid` already used in the same file.
- **Unit**: render the default template. **Manual**: feed the rendered command to the real
  binary with stdin closed. CI cannot depend on an installed codex.

## Workflow Closure
Classification: **LEAF** for Behavior 1. It changes one string in one package and adds
or changes no connector, async edge or registration. The second statement ("codex-cli
accepts it") crosses into an external binary; it is covered by the manual gate below,
which fails visibly and is required before the issue is closed.

## Behavior 1: the default Codex command carries only options codex accepts

### Test Specification
**Given** `DefaultAgentTemplates().Codex`
**When** rendered with no overrides, with a model and effort, and with a system prompt file
**Then** the text from the Codex invocation to the end equals the expected string exactly.

**Edge Cases**: empty model and effort (template defaults); explicit model and effort;
`SystemPromptFile` (adds the `CODEX_SYSTEM_PROMPT=` prefix); host with or without the
`systemd-run` prefix (test ignores everything before the invocation).

**Property** (Invariant): for any model, effort and prompt-file choice, the only `-c`
key in the command is `model_reasoning_effort`. **Domain**: model `[a-z0-9.-]{0,20}`,
effort in `"", low, medium, high`, prompt file present or absent.

**Files touched**: `internal/config/templates.go`, `internal/config/templates_test.go`,
`CHANGELOG.md`.

### TDD Cycle

#### Red: write the failing tests
**File**: `internal/config/templates_test.go`, append after line 631. No new imports.

```go
// TestDefaultCodexCommandFlags pins the whole flag list of the default Codex
// command. codex-cli rejects an unknown -c key and exits, so a stale option
// stops every new Codex pane from starting (bd-dj8tz).
func TestDefaultCodexCommandFlags(t *testing.T) {
	tests := []struct {
		name string
		vars AgentTemplateVars
		want string
	}{
		{
			name: "defaults",
			vars: AgentTemplateVars{},
			want: `codex --dangerously-bypass-approvals-and-sandbox -m 'gpt-6.1-sol' -c model_reasoning_effort='medium' --search`,
		},
		{
			name: "model and effort",
			vars: AgentTemplateVars{Model: "gpt-5.3-codex", ReasoningEffort: "low"},
			want: `codex --dangerously-bypass-approvals-and-sandbox -m 'gpt-5.3-codex' -c model_reasoning_effort='low' --search`,
		},
		{
			name: "system prompt",
			vars: AgentTemplateVars{SystemPromptFile: "/tmp/prompt.txt"},
			want: `CODEX_SYSTEM_PROMPT="$(cat '/tmp/prompt.txt')" codex --dangerously-bypass-approvals-and-sandbox -m 'gpt-6.1-sol' -c model_reasoning_effort='medium' --search`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GenerateAgentCommand(DefaultAgentTemplates().Codex, tt.vars)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// The CARGO_BUILD_JOBS and memory-limit prefix depend on the host.
			start := strings.Index(got, "CODEX_SYSTEM_PROMPT=")
			if start < 0 {
				start = strings.Index(got, "codex ")
			}
			if start < 0 {
				t.Fatalf("no codex invocation in %q", got)
			}
			if got[start:] != tt.want {
				t.Errorf("codex invocation\n got: %s\nwant: %s", got[start:], tt.want)
			}
		})
	}
}

// TestCodexCommandConfigKeys: whatever the model, effort or prompt, the default
// Codex command sets no -c key besides model_reasoning_effort. (bd-dj8tz)
func TestCodexCommandConfigKeys(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vars := AgentTemplateVars{
			Model:           rapid.StringMatching(`[a-z0-9.-]{0,20}`).Draw(rt, "model"),
			ReasoningEffort: rapid.SampledFrom([]string{"", "low", "medium", "high"}).Draw(rt, "effort"),
		}
		if rapid.Bool().Draw(rt, "prompt") {
			vars.SystemPromptFile = "/tmp/prompt.txt"
		}
		cmd, err := GenerateAgentCommand(DefaultAgentTemplates().Codex, vars)
		if err != nil {
			rt.Fatal(err)
		}
		var keys []string
		fields := strings.Fields(cmd)
		for i, field := range fields {
			if field == "-c" && i+1 < len(fields) {
				key, _, _ := strings.Cut(fields[i+1], "=")
				keys = append(keys, key)
			}
		}
		if len(keys) != 1 || keys[0] != "model_reasoning_effort" {
			rt.Fatalf("Codex -c keys = %v in %s", keys, cmd)
		}
	})
}
```

#### Green: minimal implementation
**File**: `internal/config/templates.go:325`. Delete the text
` -c model_reasoning_summary_format=experimental` (with its leading space).

Before (end of the line):
```
-c model_reasoning_effort={{shellQuote (.ReasoningEffort | default "medium")}} -c model_reasoning_summary_format=experimental --search`,
```
After:
```
-c model_reasoning_effort={{shellQuote (.ReasoningEffort | default "medium")}} --search`,
```

**File**: `CHANGELOG.md`, add as the first bullet under `## [Unreleased]` / `### Bug Fixes`:
```
- **Codex agents start again on current codex-cli (bd-dj8tz).** The default Codex launch command no longer passes `-c model_reasoning_summary_format=experimental`, which codex-cli now rejects as an unknown configuration field. A config file with its own `codex = "..."` line keeps whatever it says; remove the option there by hand.
```

#### Refactor
Nothing to refactor: one deletion, no new code path.

### Commands
Hide `cass` and `cm`, then run only the targeted tests:

```bash
cd /home/maceo/Dev/ntm
P=$(echo "$PATH" | tr ':' '\n' | while read -r d; do [ -x "$d/cass" ] || [ -x "$d/cm" ] || printf '%s:' "$d"; done); P=${P%:}

# Red (tests added, template unchanged): both tests FAIL
PATH=$P go test ./internal/config -run '^(TestDefaultCodexCommandFlags|TestCodexCommandConfigKeys)$' -count=1 -rapid.nofailfile

# Green
PATH=$P go test ./internal/config -run 'TestDefaultCodexCommandFlags|TestCodexCommandConfigKeys|TestDefaultAgentTemplates|TestCodexCommandNoHookTrustBypass|TestGenerateAgentCommand' -count=1
PATH=$P go test ./internal/cli -run '^TestAddThreads(Codex)?ReasoningEffort' -count=1

gofmt -l internal/config && PATH=$P go vet ./internal/config
```

Both outcomes were already observed with `go test -overlay` (test and fixed template
in the scratch folder, source untouched): both tests fail, then `ok`; `go vet` passes.
`-rapid.nofailfile` stops the expected red run from writing a `testdata/rapid` file.

### Success Criteria
**Automated:**
- [ ] Red: the three subtests and the property fail, each showing `model_reasoning_summary_format`
- [ ] Green: both `go test` commands print `ok`
- [ ] `gofmt -l` prints nothing; `go vet` passes

**Manual:** the real-binary gate and rollout below.

## Real-binary gate (no model session)
With stdin closed, codex parses its configuration and then stops at
`stdin is not a terminal`, so no session starts. An empty `CODEX_HOME` keeps the
user's `~/.codex/config.toml` out of the result.

```bash
cd /home/maceo/Dev/ntm && make build
S=/mnt/agent-tmp/claude-1000/s/516585969124/scratchpad/codex-plan; mkdir -p "$S/codexhome"
# $1 = an ntm binary. Takes the command that binary renders from its shell alias.
gate() {
  eval "CMD=$("$1" shell zsh | sed -n 's/^alias cod=//p')"
  OUT=$(CODEX_HOME="$S/codexhome" bash -c "$CMD </dev/null" 2>&1)
  if printf '%s' "$OUT" | grep -q 'stdin is not a terminal' &&
     ! printf '%s' "$OUT" | grep -q 'unknown configuration field'
  then echo "GATE PASS: $CMD"; else echo "GATE FAIL: $OUT"; fi
}
gate ./ntm
```
Pass: `GATE PASS`, and the printed command has no `model_reasoning_summary_format`.
This was run during planning against a throwaway build made with the same overlay
(`GATE PASS`) and against the installed `ntm` (`GATE FAIL`, unknown configuration field).

## Rollout
1. `make install-user` (writes `~/.local/bin/ntm`, the `ntm` first on PATH).
   `make install` writes `/usr/local/bin` and would not replace it.
   The build takes the whole working tree. While planning, other uncommitted work was
   present (`internal/cli/spawn.go`, `internal/agentmail/tools.go` and their tests).
   Install only once that work is finished and passing, or it ships half done.
2. `gate ntm` must print `GATE PASS`.
3. **Old commands are still stored; installing does not change them.**
   - 15 of 58 files in `~/.local/share/ntm/manifests/` contain the option, including
     `silmari-llm-asm.json`, the session where this happened.
   - For a failed Codex pane use `ntm respawn` (renders from the new default; it does not
     carry over a per-pane model, effort or persona), or, if
     relaunching by hand from the manifest command, delete
     ` -c model_reasoning_summary_format=experimental` from it first.
   - A running `ntm internal-monitor` and `alias cod` in an open shell keep the old
     string. Open a new shell; restart a monitor by respawning the session.
   - Do not rewrite manifests, and do not touch live tmux sessions without the user's go.
4. `~/.codex/config.toml` failed to parse (line 526) for a time during planning and
   parsed again at 13:50. If Codex panes still fail after the rollout, run
   `codex features list`. Do not edit that file and do not print its lines.

## Second symptom: prompt typed into the bare shell
**Decision: separate issue. No guard in this change.**
- `spawn.go:2357` types the launch command; `spawn.go:2411-2418` sends the bootstrap
  prompt 150 ms later with no check.
- `tmux.PaneAgentProcess` (`internal/tmux/session.go:1761`) can tell a bare shell from a
  running agent, but not at 150 ms: a healthy Codex may not be up yet and a failing one
  may not have exited. Codex rejects a bad option in about 40 ms after it starts, but
  shell and `systemd-run` startup come first.
- A correct guard needs a wait-until-running-or-exited policy, the same treatment for
  the CASS, recovery and user-prompt sends, and a failed status in spawn's result.
  That is new behaviour, not a small edit.

Suggested issue (do not create from this plan): "spawn types prompts into a bare shell
when an agent exits at launch, and reports success" (bug, P2).

## Suggested follow-up issues (do not create from this plan)
- spawn types prompts into a bare shell when an agent exits at launch (above).
- `internal/context/rotation.go:199-205` appears to send the Codex template to a pane
  without rendering it (read, not executed).
- codex-cli 0.180.0 calls `-c model_reasoning_effort` deprecated; move it before it is removed.

## Review
`2026-12-30-13-52-tdd-codex-default-command-removed-option-REVIEW.md`: C1 (stored
manifests) is in Rollout step 3; C2 (property code) is in the Red step; W1 (scripted
gate) is in the gate section; W2 (running processes) is in Rollout step 3.

## References
- Issue: bd-dj8tz
- Patterns: `internal/config/templates_test.go:614` (Codex command property test)
