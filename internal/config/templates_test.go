package config

import (
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestGenerateAgentCommand_LegacyMode(t *testing.T) {
	// Test that commands without template syntax are returned as-is
	// when no model override is specified
	tests := []struct {
		name     string
		template string
		vars     AgentTemplateVars
		want     string
	}{
		{
			name:     "plain command no model",
			template: "claude --dangerously-skip-permissions",
			vars:     AgentTemplateVars{},
			want:     "claude --dangerously-skip-permissions",
		},
		{
			name:     "codex command no model",
			template: "codex -m gpt-4",
			vars:     AgentTemplateVars{},
			want:     "codex -m gpt-4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GenerateAgentCommand(tt.template, tt.vars)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGenerateAgentCommand_LegacyModeModelOverrideGuard(t *testing.T) {
	// Test that legacy (non-template) commands fail fast when a model
	// override is specified, rather than silently dropping it.
	tests := []struct {
		name     string
		template string
		vars     AgentTemplateVars
	}{
		{
			name:     "plain command with model override",
			template: "claude --dangerously-skip-permissions",
			vars:     AgentTemplateVars{Model: "opus", ModelRequested: true},
		},
		{
			name:     "codex command with model override",
			template: "codex -m gpt-4",
			vars:     AgentTemplateVars{Model: "gpt-4", ModelRequested: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := GenerateAgentCommand(tt.template, tt.vars)
			if err == nil {
				t.Fatal("expected error for model override on legacy command, got nil")
			}
			if !strings.Contains(err.Error(), "model override") {
				t.Errorf("error should mention 'model override', got: %v", err)
			}
			if !strings.Contains(err.Error(), tt.vars.Model) {
				t.Errorf("error should mention the model %q, got: %v", tt.vars.Model, err)
			}
		})
	}
}

func TestGenerateAgentCommand_TemplateModelOverrideGuard(t *testing.T) {
	_, err := GenerateAgentCommand(`agent --session {{.SessionName}}`, AgentTemplateVars{
		Model:          "claude-opus-4",
		ModelRequested: true,
		SessionName:    "demo",
	})
	if err == nil {
		t.Fatal("expected error for template that ignores requested model, got nil")
	}
	if !strings.Contains(err.Error(), "does not reference .Model or .ModelAlias") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGenerateAgentCommand_DefaultModelDoesNotTriggerLegacyGuard(t *testing.T) {
	got, err := GenerateAgentCommand("claude --dangerously-skip-permissions", AgentTemplateVars{
		Model: "claude-opus-4-8",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "claude --dangerously-skip-permissions" {
		t.Fatalf("got %q, want legacy command unchanged", got)
	}
}

func TestGenerateAgentCommand_TemplateMode(t *testing.T) {
	tests := []struct {
		name     string
		template string
		vars     AgentTemplateVars
		want     string
	}{
		{
			name:     "model injection",
			template: `claude --model {{.Model}}`,
			vars:     AgentTemplateVars{Model: "claude-opus-4"},
			want:     "claude --model claude-opus-4",
		},
		{
			name:     "conditional model",
			template: `claude{{if .Model}} --model {{.Model}}{{end}}`,
			vars:     AgentTemplateVars{Model: "claude-sonnet-4"},
			want:     "claude --model claude-sonnet-4",
		},
		{
			name:     "conditional model empty",
			template: `claude{{if .Model}} --model {{.Model}}{{end}}`,
			vars:     AgentTemplateVars{Model: ""},
			want:     "claude",
		},
		{
			name:     "default function",
			template: `codex -m {{.Model | default "gpt-4"}}`,
			vars:     AgentTemplateVars{Model: ""},
			want:     "codex -m gpt-4",
		},
		{
			name:     "default function with value",
			template: `codex -m {{.Model | default "gpt-4"}}`,
			vars:     AgentTemplateVars{Model: "o1"},
			want:     "codex -m o1",
		},
		{
			name:     "session name",
			template: `agent --session {{.SessionName}}`,
			vars:     AgentTemplateVars{SessionName: "myproject"},
			want:     "agent --session myproject",
		},
		{
			name:     "pane index",
			template: `agent --pane {{.PaneIndex}}`,
			vars:     AgentTemplateVars{PaneIndex: 3},
			want:     "agent --pane 3",
		},
		{
			name:     "agent type",
			template: `agent --type {{.AgentType}}`,
			vars:     AgentTemplateVars{AgentType: "cc"},
			want:     "agent --type cc",
		},
		{
			name:     "eq function true",
			template: `gemini{{if eq .Model "flash"}} --fast{{end}}`,
			vars:     AgentTemplateVars{Model: "flash"},
			want:     "gemini --fast",
		},
		{
			name:     "eq function false",
			template: `gemini{{if eq .Model "flash"}} --fast{{end}}`,
			vars:     AgentTemplateVars{Model: "pro"},
			want:     "gemini",
		},
		{
			name:     "multiple variables",
			template: `agent --model {{.Model}} --session {{.SessionName}} --pane {{.PaneIndex}}`,
			vars: AgentTemplateVars{
				Model:       "claude-opus-4",
				SessionName: "test",
				PaneIndex:   2,
			},
			want: "agent --model claude-opus-4 --session test --pane 2",
		},
		{
			name:     "legacy NODE_OPTIONS template (backward compat)",
			template: `NODE_OPTIONS="--max-old-space-size=32768" claude --dangerously-skip-permissions{{if .Model}} --model {{.Model}}{{end}}`,
			vars:     AgentTemplateVars{Model: "claude-opus-4-20250514"},
			want:     `NODE_OPTIONS="--max-old-space-size=32768" claude --dangerously-skip-permissions --model claude-opus-4-20250514`,
		},
		{
			name:     "contains function",
			template: `agent{{if contains .Model "opus"}} --premium{{end}}`,
			vars:     AgentTemplateVars{Model: "claude-opus-4"},
			want:     "agent --premium",
		},
		{
			name:     "lower function",
			template: `agent --model {{lower .Model}}`,
			vars:     AgentTemplateVars{Model: "OPUS"},
			want:     "agent --model opus",
		},
		{
			name:     "quoted argument with spaces",
			template: `echo '{{.Model}}'`,
			vars:     AgentTemplateVars{Model: "hello  world"},
			want:     "echo 'hello  world'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GenerateAgentCommand(tt.template, tt.vars)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGenerateAgentCommand_Error(t *testing.T) {
	tests := []struct {
		name     string
		template string
		vars     AgentTemplateVars
	}{
		{
			name:     "invalid template syntax",
			template: "claude {{.InvalidSyntax",
			vars:     AgentTemplateVars{},
		},
		{
			name:     "unclosed action",
			template: "claude {{if .Model}}",
			vars:     AgentTemplateVars{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := GenerateAgentCommand(tt.template, tt.vars)
			if err == nil {
				t.Error("expected error, got nil")
			}
		})
	}
}

func TestIsTemplateCommand(t *testing.T) {
	tests := []struct {
		cmd  string
		want bool
	}{
		{"claude --skip-permissions", false},
		{"claude {{.Model}}", true},
		{"claude{{if .Model}} --model{{end}}", true},
		{"codex -m gpt-4", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.cmd, func(t *testing.T) {
			if got := IsTemplateCommand(tt.cmd); got != tt.want {
				t.Errorf("IsTemplateCommand(%q) = %v, want %v", tt.cmd, got, tt.want)
			}
		})
	}
}

func TestDefaultAgentTemplates(t *testing.T) {
	templates := DefaultAgentTemplates()

	// Verify all templates are valid
	vars := AgentTemplateVars{
		Model:       "test-model",
		ModelAlias:  "test",
		SessionName: "testsession",
		PaneIndex:   1,
		AgentType:   "cc",
		ProjectDir:  "/test/dir",
	}

	// Test Claude template
	_, err := GenerateAgentCommand(templates.Claude, vars)
	if err != nil {
		t.Errorf("Claude template failed: %v", err)
	}

	// Test Codex template
	_, err = GenerateAgentCommand(templates.Codex, vars)
	if err != nil {
		t.Errorf("Codex template failed: %v", err)
	}

	// Test Gemini template
	_, err = GenerateAgentCommand(templates.Gemini, vars)
	if err != nil {
		t.Errorf("Gemini template failed: %v", err)
	}

	// Opencode template (ntm#193): must carry a {{.Model}} placeholder so
	// `--oc=N:provider/model` is honored instead of rejected, and so Agent
	// Mail registration receives a non-empty model.
	if templates.Opencode == "" {
		t.Fatal("Opencode default template must not be empty")
	}
	if templates.Opencode != DefaultOpencodeCommand {
		t.Errorf("templates.Opencode = %q, want DefaultOpencodeCommand %q", templates.Opencode, DefaultOpencodeCommand)
	}
	if !IsTemplateCommand(templates.Opencode) {
		t.Error("Opencode template should be recognized as a template command (no {{...}} placeholder)")
	}
	// With a model, --model renders. The reasoning-effort hint is deliberately
	// NOT emitted as `--variant`: that flag is not accepted by the root
	// `opencode` TUI command an interactive pane launches (it exists only on
	// `opencode run`; anomalyco/opencode#7354 / PR #7358 still unmerged), so
	// emitting it would break the launch. ReasoningEffort is therefore inert
	// for opencode and must not leave a dangling flag.
	ocFull, err := GenerateAgentCommand(templates.Opencode, AgentTemplateVars{Model: "zai-coding-plan/glm-5.2", ReasoningEffort: "high"})
	if err != nil {
		t.Fatalf("Opencode template failed: %v", err)
	}
	if ocFull != "opencode --model 'zai-coding-plan/glm-5.2'" {
		t.Errorf("Opencode model+effort render = %q", ocFull)
	}
	// With no model, the command degrades to the bare binary (no dangling flags).
	ocBare, err := GenerateAgentCommand(templates.Opencode, AgentTemplateVars{})
	if err != nil {
		t.Fatalf("Opencode bare template failed: %v", err)
	}
	if ocBare != "opencode" {
		t.Errorf("Opencode no-model render = %q, want %q", ocBare, "opencode")
	}
}

func TestDefaultAgentTemplates_ShellQuoting(t *testing.T) {
	vars := AgentTemplateVars{
		Model:            "model name; rm -rf /",
		SystemPromptFile: "/tmp/prompt file's.txt",
	}

	templates := DefaultAgentTemplates()

	// check verifies that a template correctly shell-quotes both the model and
	// the system prompt file (for agents that support the system-prompt-file flag).
	check := func(name, tmpl string) {
		cmd, err := GenerateAgentCommand(tmpl, vars)
		if err != nil {
			t.Fatalf("%s template: %v", name, err)
		}
		quotedModel := ShellQuote(vars.Model)
		quotedFile := ShellQuote(vars.SystemPromptFile)

		if !strings.Contains(cmd, quotedModel) {
			t.Fatalf("%s template should contain quoted model %q, got: %s", name, quotedModel, cmd)
		}
		if !strings.Contains(cmd, quotedFile) {
			t.Fatalf("%s template should contain quoted system prompt file %q, got: %s", name, quotedFile, cmd)
		}
		// Ensure unquoted value is not present to guard against injection
		if strings.Contains(cmd, vars.Model) && !strings.Contains(cmd, quotedModel) {
			t.Fatalf("%s template appears to include unquoted model: %s", name, cmd)
		}
	}

	// checkModelOnly verifies shell-quoting of the model only — for agents where
	// system-prompt-file injection is not supported via CLI flags (e.g. Gemini,
	// which removed --system-instruction-file in v0.31.0).
	checkModelOnly := func(name, tmpl string) {
		cmd, err := GenerateAgentCommand(tmpl, vars)
		if err != nil {
			t.Fatalf("%s template: %v", name, err)
		}
		quotedModel := ShellQuote(vars.Model)
		if !strings.Contains(cmd, quotedModel) {
			t.Fatalf("%s template should contain quoted model %q, got: %s", name, quotedModel, cmd)
		}
		if strings.Contains(cmd, vars.Model) && !strings.Contains(cmd, quotedModel) {
			t.Fatalf("%s template appears to include unquoted model: %s", name, cmd)
		}
	}

	check("claude", templates.Claude)
	check("codex", templates.Codex)
	// Gemini dropped --system-instruction-file in v0.31.0; only model quoting applies.
	checkModelOnly("gemini", templates.Gemini)
}

// TestShellQuote_Branches tests both branches of ShellQuote.
func TestShellQuote_Branches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty string", "", "''"},
		{"plain text", "hello", "'hello'"},
		{"single quote", "it's", "'it'\\''s'"},
		{"only single quote", "'", "''\\'''"},
		{"multiple single quotes", "a''b", "'a'\\'''\\''b'"},
		{"no special chars", "abc123", "'abc123'"},
		{"with spaces", "hello world", "'hello world'"},
		{"with semicolons", "cmd; rm -rf /", "'cmd; rm -rf /'"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ShellQuote(tc.input)
			if got != tc.want {
				t.Errorf("ShellQuote(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestTemplateFunctions(t *testing.T) {
	tests := []struct {
		name     string
		template string
		vars     AgentTemplateVars
		want     string
	}{
		{
			name:     "ne function true",
			template: `{{if ne .Model ""}}-m {{.Model}}{{end}}`,
			vars:     AgentTemplateVars{Model: "opus"},
			want:     "-m opus",
		},
		{
			name:     "ne function false",
			template: `{{if ne .Model ""}}-m {{.Model}}{{end}}`,
			vars:     AgentTemplateVars{Model: ""},
			want:     "",
		},
		{
			name:     "hasPrefix",
			template: `{{if hasPrefix .Model "claude"}}claude-family{{end}}`,
			vars:     AgentTemplateVars{Model: "claude-opus-4"},
			want:     "claude-family",
		},
		{
			name:     "hasSuffix",
			template: `{{if hasSuffix .Model "-4"}}v4{{end}}`,
			vars:     AgentTemplateVars{Model: "claude-opus-4"},
			want:     "v4",
		},
		{
			name:     "upper function",
			template: `{{upper .AgentType}}`,
			vars:     AgentTemplateVars{AgentType: "cc"},
			want:     "CC",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GenerateAgentCommand(tt.template, tt.vars)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCargoBuildJobs_ReturnsValidPositiveInteger checks the shape of
// cargoBuildJobs' output rather than its exact value, since the value is
// derived from the host's real memory (via memLimitMBValue/systemMemoryMB),
// which is not mocked here — consistent with how memLimitMB itself has no
// exact-value test.
func TestCargoBuildJobs_ReturnsValidPositiveInteger(t *testing.T) {
	got := cargoBuildJobs()
	n, err := strconv.Atoi(got)
	if err != nil {
		t.Fatalf("cargoBuildJobs() = %q, not a valid integer: %v", got, err)
	}
	if n < 1 {
		t.Errorf("cargoBuildJobs() = %d, want >= 1", n)
	}
}

// TestMemLimitPrefix_MemoryHighBelowMemoryMax checks the relationship
// between MemoryHigh and MemoryMax when memLimitPrefix is non-empty (i.e.
// this environment has a systemd user session, as hasSystemdUserSession
// gates). On environments without one (Docker/WSL1/darwin/CI without a user
// session bus), memLimitPrefix returns "" and the test has nothing to check
// — mirroring how TestDefaultAgentTemplates already treats this as
// environment-gated rather than asserting exact prefix content.
func TestMemLimitPrefix_MemoryHighBelowMemoryMax(t *testing.T) {
	prefix := memLimitPrefix()
	if prefix == "" {
		t.Skip("memLimitPrefix() is empty in this environment (no systemd user session); nothing to check")
	}
	if !strings.Contains(prefix, "MemoryMax=") {
		t.Fatalf("memLimitPrefix() = %q, missing MemoryMax=", prefix)
	}
	if !strings.Contains(prefix, "MemoryHigh=") {
		t.Fatalf("memLimitPrefix() = %q, missing MemoryHigh=", prefix)
	}

	maxMB := mustExtractPropertyMB(t, prefix, "MemoryMax=")
	highMB := mustExtractPropertyMB(t, prefix, "MemoryHigh=")
	if highMB >= maxMB {
		t.Errorf("MemoryHigh=%dM should be strictly below MemoryMax=%dM", highMB, maxMB)
	}
	wantHigh := int(float64(maxMB) * memHighFraction)
	if highMB != wantHigh {
		t.Errorf("MemoryHigh=%dM, want %dM (%.0f%% of MemoryMax)", highMB, wantHigh, memHighFraction*100)
	}
}

// mustExtractPropertyMB parses the "<value>M" that follows a "-p
// <property>=" style token (e.g. "MemoryMax=") out of a memLimitPrefix()
// string like "systemd-run --user --scope -q -p MemoryMax=16384M -p
// MemoryHigh=13107M".
func mustExtractPropertyMB(t *testing.T, prefix, property string) int {
	t.Helper()
	idx := strings.Index(prefix, property)
	if idx == -1 {
		t.Fatalf("property %q not found in %q", property, prefix)
	}
	rest := prefix[idx+len(property):]
	end := strings.IndexAny(rest, " \t")
	if end != -1 {
		rest = rest[:end]
	}
	rest = strings.TrimSuffix(rest, "M")
	n, err := strconv.Atoi(rest)
	if err != nil {
		t.Fatalf("could not parse %q value from %q: %v", property, rest, err)
	}
	return n
}

// TestPerAgentExpectedMemMB_DefaultsAndOverride checks that admission sizing
// falls back to defaultPerAgentExpectedMemMB when unconfigured, and honors an
// explicit operator override — distinct from and unaffected by
// PerAgentMemLimitMB, which is host-memory-derived.
func TestPerAgentExpectedMemMB_DefaultsAndOverride(t *testing.T) {
	if got := PerAgentExpectedMemMB(nil); got != defaultPerAgentExpectedMemMB {
		t.Errorf("PerAgentExpectedMemMB(nil) = %d, want %d", got, defaultPerAgentExpectedMemMB)
	}

	cfg := Default()
	if got := PerAgentExpectedMemMB(cfg); got != defaultPerAgentExpectedMemMB {
		t.Errorf("PerAgentExpectedMemMB(default cfg) = %d, want %d", got, defaultPerAgentExpectedMemMB)
	}

	cfg.SpawnPacing.Headroom.PerAgentExpectedMemMB = 4096
	if got := PerAgentExpectedMemMB(cfg); got != 4096 {
		t.Errorf("PerAgentExpectedMemMB(overridden cfg) = %d, want 4096", got)
	}

	// Explicitly re-zeroing the override falls back to the default rather
	// than admitting a zero-sized (i.e. unbounded) per-agent estimate.
	cfg.SpawnPacing.Headroom.PerAgentExpectedMemMB = 0
	if got := PerAgentExpectedMemMB(cfg); got != defaultPerAgentExpectedMemMB {
		t.Errorf("PerAgentExpectedMemMB(re-zeroed cfg) = %d, want %d", got, defaultPerAgentExpectedMemMB)
	}
}

// TestPerAgentExpectedMemMB_FarBelowLimit guards the actual bug this
// function exists to fix (bd-oom-headroom): admission math must never again
// use the enforcement ceiling (PerAgentMemLimitMB, clamped up to 16384MB) as
// the expected per-agent demand, which made N agents unspawnable unless N *
// 16384MB fit in available memory regardless of host size.
func TestPerAgentExpectedMemMB_FarBelowLimit(t *testing.T) {
	expected := PerAgentExpectedMemMB(nil)
	limit := PerAgentMemLimitMB()
	// Not a strict "<": PerAgentMemLimitMB floors at 2048MB on hosts with
	// <8GB total RAM, which can coincide with defaultPerAgentExpectedMemMB.
	// What must never happen is the estimate exceeding the ceiling.
	if expected > limit {
		t.Errorf("PerAgentExpectedMemMB() = %d must not exceed PerAgentMemLimitMB() = %d", expected, limit)
	}
}

// TestDefaultAgentTemplates_CargoBuildJobs checks that Claude, Codex, and
// Gemini all render a CARGO_BUILD_JOBS= assignment (unconditional, unlike
// memLimitPrefix, so this does not need environment gating).
func TestDefaultAgentTemplates_CargoBuildJobs(t *testing.T) {
	templates := DefaultAgentTemplates()
	vars := AgentTemplateVars{AgentType: "cc"}

	for name, tmpl := range map[string]string{
		"Claude": templates.Claude,
		"Codex":  templates.Codex,
		"Gemini": templates.Gemini,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := GenerateAgentCommand(tmpl, vars)
			if err != nil {
				t.Fatalf("%s template failed: %v", name, err)
			}
			if !strings.Contains(got, "CARGO_BUILD_JOBS=") {
				t.Errorf("%s rendered command %q missing CARGO_BUILD_JOBS=", name, got)
			}
		})
	}
}

// TestCodexCommandNoHookTrustBypass: you approve Codex hooks (or ntm saves the
// approval for its own entry), so ntm's Codex command never skips Codex's
// hook trust check. (Loop 7, Behavior 13)
func TestCodexCommandNoHookTrustBypass(t *testing.T) {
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
		if strings.Contains(cmd, "bypass-hook-trust") || strings.Contains(cmd, "bypass_hook_trust") {
			rt.Fatalf("Codex command skips hook trust: %s", cmd)
		}
	})
}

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
