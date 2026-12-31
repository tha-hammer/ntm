package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	agentpkg "github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/checkpoint"
	"github.com/Dicklesworthstone/ntm/internal/cm"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/events"
	"github.com/Dicklesworthstone/ntm/internal/persona"
	"github.com/Dicklesworthstone/ntm/internal/ratelimit"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/internal/worktrees"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
	"pgregory.net/rapid"
)

// TestSpawnMemoryEstimateCounts_FromAgentsSlice covers Behavior 7 of the
// live-polled per-agent memory estimation TDD plan: when opts.Agents is
// populated (the AgentSpecs-flattened path), per-type counts are grouped
// from its canonical Type, not the legacy count fields.
func TestSpawnMemoryEstimateCounts_FromAgentsSlice(t *testing.T) {
	t.Parallel()

	opts := SpawnOptions{
		Agents: []FlatAgent{
			{Type: "cc"}, {Type: "cc"}, {Type: "claude-code"}, // all canonicalize to cc
			{Type: "cod"},
		},
		// Legacy fields set too, to prove they're ignored when Agents is populated.
		CCCount: 99,
	}
	got := spawnMemoryEstimateCounts(opts)

	want := map[agentpkg.AgentType]int{
		agentpkg.AgentTypeClaudeCode: 3,
		agentpkg.AgentTypeCodex:      1,
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("got[%q] = %d, want %d", k, got[k], v)
		}
	}
}

// TestSpawnMemoryEstimateCounts_LegacyCounts covers the fallback path: no
// opts.Agents, so counts come from the explicit --cc/--cod/etc fields.
func TestSpawnMemoryEstimateCounts_LegacyCounts(t *testing.T) {
	t.Parallel()

	opts := SpawnOptions{CCCount: 2, CodCount: 0, GmiCount: 1, AiderCount: 1}
	got := spawnMemoryEstimateCounts(opts)

	want := map[agentpkg.AgentType]int{
		agentpkg.AgentTypeClaudeCode: 2,
		agentpkg.AgentTypeGemini:     1,
		agentpkg.AgentTypeAider:      1,
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("got[%q] = %d, want %d", k, got[k], v)
		}
	}
	if _, ok := got[agentpkg.AgentTypeCodex]; ok {
		t.Errorf("zero-count CodCount must be excluded, got %+v", got)
	}
}

func TestShouldSuperviseAgentMailDaemon_DefaultsExternal(t *testing.T) {
	oldCfg := cfg
	t.Cleanup(func() { cfg = oldCfg })

	cfg = nil
	if shouldSuperviseAgentMailDaemon() {
		t.Fatal("nil config should not supervise Agent Mail")
	}

	cfg = config.Default()
	if shouldSuperviseAgentMailDaemon() {
		t.Fatal("default config should leave Agent Mail externally managed")
	}

	enabled := true
	cfg.AgentMail.SupervisorEnabled = &enabled
	if !shouldSuperviseAgentMailDaemon() {
		t.Fatal("explicit supervisor_enabled=true should supervise Agent Mail")
	}

	cfg.AgentMail.Enabled = false
	if shouldSuperviseAgentMailDaemon() {
		t.Fatal("agent_mail.enabled=false should disable Agent Mail supervision")
	}
}

func TestResolveSpawnProjectDirUsesOverride(t *testing.T) {
	projectDir := t.TempDir()

	got, err := resolveSpawnProjectDir(SpawnOptions{
		Session:            "resume-target",
		ProjectDirOverride: projectDir,
	})
	if err != nil {
		t.Fatalf("resolveSpawnProjectDir() error = %v", err)
	}
	if got != projectDir {
		t.Fatalf("project dir = %q, want %q", got, projectDir)
	}
}

func TestResolveSpawnProjectDirRejectsRelativeOverride(t *testing.T) {
	_, err := resolveSpawnProjectDir(SpawnOptions{
		Session:            "resume-target",
		ProjectDirOverride: "relative/project",
	})
	if err == nil {
		t.Fatal("expected relative override error")
	}
	if !strings.Contains(err.Error(), "must be absolute") {
		t.Fatalf("expected absolute-path error, got %v", err)
	}
}

// TestBuildSpawnManifestSnapshotsEffectiveResiliencePolicy covers Behavior
// 1 of the periodic orphan-sweep TDD plan: buildSpawnManifest freezes the
// effective spawn-time policy — including an explicit false — into the
// manifest, exactly mirroring the existing AutoRestart-override contract.
func TestBuildSpawnManifestSnapshotsEffectiveResiliencePolicy(t *testing.T) {
	agents := []resilience.AgentConfig{
		{PaneID: "%0", PaneIndex: 0, Type: "cc", Model: "opus-4", Command: "claude"},
	}

	cases := []struct {
		name            string
		optsAutoRestart bool
		cfgAutoRestart  bool
		cfgReapOnExit   bool
		wantAutoRestart bool
	}{
		{"both false", false, false, false, false},
		{"opts overrides autorestart", true, false, false, true},
		{"cfg overrides autorestart", false, true, false, true},
		{"reap explicit true, autorestart false", false, false, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := SpawnOptions{Session: "test-session", AutoRestart: tc.optsAutoRestart}
			effectiveCfg := config.Default()
			effectiveCfg.Resilience.AutoRestart = tc.cfgAutoRestart
			effectiveCfg.Resilience.ReapOrphansOnExit = tc.cfgReapOnExit

			manifest := buildSpawnManifest(opts, effectiveCfg, "/tmp/project", agents)

			if manifest.Session != "test-session" {
				t.Errorf("Session = %q, want test-session", manifest.Session)
			}
			if manifest.ProjectDir != "/tmp/project" {
				t.Errorf("ProjectDir = %q, want /tmp/project", manifest.ProjectDir)
			}
			if len(manifest.Agents) != 1 || manifest.Agents[0].PaneID != "%0" {
				t.Errorf("Agents = %+v, want the supplied agent slice", manifest.Agents)
			}
			if manifest.AutoRestart != tc.wantAutoRestart {
				t.Errorf("AutoRestart = %v, want %v", manifest.AutoRestart, tc.wantAutoRestart)
			}
			if manifest.ReapOrphansOnExit != tc.cfgReapOnExit {
				t.Errorf("ReapOrphansOnExit = %v, want %v (explicit value snapshotted, not defaulted)", manifest.ReapOrphansOnExit, tc.cfgReapOnExit)
			}
		})
	}
}

func TestMonitorProcessPattern_MatchesExactSessionOnly(t *testing.T) {
	pattern := regexp.MustCompile(monitorProcessPatternForExecutable("/usr/local/bin/ntm-dev", "proj"))

	if !pattern.MatchString("/usr/local/bin/ntm-dev internal-monitor proj") {
		t.Fatal("expected exact executable/session monitor command to match")
	}
	if pattern.MatchString("/usr/local/bin/ntm-dev internal-monitor proj2") {
		t.Fatal("expected prefix-sharing session name not to match")
	}
	if pattern.MatchString("/usr/local/bin/ntm-dev2 internal-monitor proj") {
		t.Fatal("expected prefix-sharing executable name not to match")
	}
}

// Loop 5, Behavior 12: buildSpawnManifest freezes the idle nudge's interval.
func TestBuildSpawnManifest_FreezesIdleNudgeInterval(t *testing.T) {
	cfg := config.Default()
	cfg.AgentMail.IdleNudgeIntervalSeconds = 7
	manifest := buildSpawnManifest(SpawnOptions{Session: "nudge"}, cfg, "/tmp/project", nil)
	if manifest.IdleNudgeIntervalSeconds != 7 || manifest.IdleNudgeInterval() != 7*time.Second {
		t.Fatalf("manifest = %+v", manifest)
	}
	cfg.AgentMail.IdleNudgeIntervalSeconds = 0
	if got := buildSpawnManifest(SpawnOptions{Session: "nudge"}, cfg, "/tmp/project", nil).IdleNudgeInterval(); got != 30*time.Second {
		t.Fatalf("default interval = %s, want 30s", got)
	}
	// Loop 5, Behavior 25: the nudge switch is frozen as "disabled", so an
	// old manifest reads as on. Agent Mail off turns the nudge off too.
	cfg.AgentMail.Enabled = true
	if buildSpawnManifest(SpawnOptions{Session: "nudge"}, cfg, "/tmp/project", nil).IdleNudgeDisabled {
		t.Fatal("nudge disabled in the manifest with the switch on")
	}
	off := false
	cfg.AgentMail.IdleNudgeEnabled = &off
	if !buildSpawnManifest(SpawnOptions{Session: "nudge"}, cfg, "/tmp/project", nil).IdleNudgeDisabled {
		t.Fatal("nudge not disabled in the manifest with the switch off")
	}
	cfg.AgentMail.IdleNudgeEnabled = nil
	cfg.AgentMail.Enabled = false
	if !buildSpawnManifest(SpawnOptions{Session: "nudge"}, cfg, "/tmp/project", nil).IdleNudgeDisabled {
		t.Fatal("nudge not disabled in the manifest with Agent Mail off")
	}
	// Loop 5 Sprint 3: the keystroke quiet period is frozen the same way.
	cfg.AgentMail.HumanTypingQuietSeconds = 2
	if got := buildSpawnManifest(SpawnOptions{Session: "nudge"}, cfg, "/tmp/project", nil).HumanTypingQuiet(); got != 2*time.Second {
		t.Fatalf("quiet period = %s, want 2s", got)
	}
}

// Loop 5, Behavior 12: spawn saves the manifest even when it doesn't launch the
// monitor, so a monitor started later, as in these tests, reads it.
func TestClosure_SpawnSavesManifestWithoutLaunchingMonitor(t *testing.T) {
	env := newClosureEnv(t)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "\n[agent_mail]\nidle_nudge_interval_seconds = 3\n")
	gitInitForTest(t, env.projectDir("manifesttest"))
	env.run(t, "execute", "spawn", "manifesttest", "--cc=1")
	capture.waitForAgents(t, 1, 20*time.Second)

	t.Setenv("XDG_DATA_HOME", env.dataDir())
	manifest, err := resilience.LoadManifest("manifesttest")
	if err != nil {
		t.Fatalf("no manifest after spawn: %v", err)
	}
	if len(manifest.Agents) != 1 || manifest.IdleNudgeInterval() != 3*time.Second || manifest.ProjectDir != env.projectDir("manifesttest") {
		t.Fatalf("manifest = %+v", manifest)
	}
	if isMonitorAlive("manifesttest") {
		t.Fatal("spawn launched a monitor from a test binary")
	}
}

// startFakeMonitor starts this test binary with the command line
// "<binary> internal-monitor <session>". It only sleeps, so pgrep and pkill
// see exactly what they see for a real monitor.
func startFakeMonitor(t *testing.T, session string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "internal-monitor", session)
	cmd.Env = append(os.Environ(), closureHelperModeEnv+"=sleep")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake monitor: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	fakeMonitorExits.Store(cmd, exited)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	return cmd
}

// fakeMonitorExits maps a fake monitor to the channel closed when it exits.
var fakeMonitorExits sync.Map

func fakeMonitorExited(cmd *exec.Cmd, within time.Duration) bool {
	value, _ := fakeMonitorExits.Load(cmd)
	select {
	case <-value.(chan struct{}):
		return true
	case <-time.After(within):
		return false
	}
}

// Behavior 1 (bd-ndisv): the monitor's pattern works with the real pgrep and
// pkill, which reject the (?:...) groups Go's regexp accepts.
func TestMonitorPattern_RealPgrep(t *testing.T) {
	for _, tool := range []string{"pgrep", "pkill"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is required: %v", tool, err)
		}
	}
	session := fmt.Sprintf("mon-test-%d", os.Getpid())
	proc := startFakeMonitor(t, session)
	deadline := time.Now().Add(2 * time.Second)
	for !isMonitorAlive(session) {
		if time.Now().After(deadline) {
			t.Fatal("isMonitorAlive = false with the monitor running")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, other := range []string{session + "-2", "mon-test-" + strconv.Itoa(os.Getpid()+1), "mon"} {
		if isMonitorAlive(other) {
			t.Fatalf("isMonitorAlive(%q) matched the monitor for %q", other, session)
		}
	}
	if err := killExistingMonitorProcess(session); err != nil {
		t.Fatalf("killExistingMonitorProcess: %v", err)
	}
	if !fakeMonitorExited(proc, 2*time.Second) {
		t.Fatal("the monitor is still running after killExistingMonitorProcess")
	}
}

// Behavior 1 property: for any valid session names s and t, the real pgrep
// finds a monitor for s with s's pattern and not with t's.
func TestMonitorPattern_RealPgrepProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.StringMatching(`[a-zA-Z0-9][a-zA-Z0-9_-]{0,19}`)
		s := name.Draw(rt, "s")
		other := name.Filter(func(v string) bool { return v != s }).Draw(rt, "t")
		proc := startFakeMonitor(t, s)
		defer func() { _ = proc.Process.Kill() }()
		pattern := monitorProcessPattern(s)
		found := false
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if out, _ := exec.Command("pgrep", "-f", pattern).Output(); strings.Contains(string(out), strconv.Itoa(proc.Process.Pid)) {
				found = true
				break
			}
		}
		if !found {
			rt.Fatalf("pgrep with the pattern for %q didn't find its monitor", s)
		}
		if out, _ := exec.Command("pgrep", "-f", monitorProcessPattern(other)).Output(); strings.Contains(string(out), strconv.Itoa(proc.Process.Pid)) {
			rt.Fatalf("the pattern for %q found the monitor for %q", other, s)
		}
	})
}

// Behavior 1 (bd-ndisv): ntm kill leaves the monitor alone. The monitor sees
// the session end, cleans up and exits by itself.
func TestClosure_KillLeavesMonitorToItself(t *testing.T) {
	env := newClosureEnv(t)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	gitInitForTest(t, env.projectDir("killtest"))
	env.run(t, "execute", "spawn", "killtest", "--cc=1")
	capture.waitForAgents(t, 1, 20*time.Second)
	proc := startFakeMonitor(t, "killtest")
	for deadline := time.Now().Add(2 * time.Second); !isMonitorAlive("killtest"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("isMonitorAlive = false with the monitor running")
		}
	}
	env.run(t, "execute", "kill", "killtest", "--force")
	if fakeMonitorExited(proc, time.Second) {
		t.Fatal("ntm kill stopped the monitor; it should leave the monitor to clean up itself")
	}
}

func TestResolveSpawnPanePrompt_UsesZeroBasedAgentOrder(t *testing.T) {

	opts := SpawnOptions{
		Prompt:         "global fallback",
		MarchingOrders: map[int]string{0: "first agent task", 1: "second agent task"},
		DefaultPrompts: config.PromptsConfig{
			CCDefault:  "claude default",
			CodDefault: "codex default",
		},
	}

	firstPrompt, err := resolveSpawnPanePrompt(opts, AgentTypeClaude, 0)
	if err != nil {
		t.Fatalf("resolveSpawnPanePrompt(first) error = %v", err)
	}
	if firstPrompt != "claude default\n\nfirst agent task" {
		t.Fatalf("first prompt = %q, want %q", firstPrompt, "claude default\n\nfirst agent task")
	}

	secondPrompt, err := resolveSpawnPanePrompt(opts, AgentTypeCodex, 1)
	if err != nil {
		t.Fatalf("resolveSpawnPanePrompt(second) error = %v", err)
	}
	if secondPrompt != "codex default\n\nsecond agent task" {
		t.Fatalf("second prompt = %q, want %q", secondPrompt, "codex default\n\nsecond agent task")
	}
}

func TestSpawnHasPromptDelivery_RecognizesDefaultAndMarchingPrompts(t *testing.T) {

	if !spawnHasPromptDelivery(SpawnOptions{
		Agents: []FlatAgent{{Type: AgentTypeClaude, Index: 1}},
		DefaultPrompts: config.PromptsConfig{
			CCDefault: "default instructions",
		},
	}) {
		t.Fatal("expected default prompt to count as prompt delivery")
	}

	if !spawnHasPromptDelivery(SpawnOptions{
		Agents:         []FlatAgent{{Type: AgentTypeClaude, Index: 1}, {Type: AgentTypeGemini, Index: 1}},
		MarchingOrders: map[int]string{1: "second agent only"},
	}) {
		t.Fatal("expected marching orders to count as prompt delivery")
	}

	if spawnHasPromptDelivery(SpawnOptions{
		Agents: []FlatAgent{{Type: AgentTypeClaude, Index: 1}},
	}) {
		t.Fatal("expected no prompt delivery when no prompt sources are configured")
	}
}

func TestWaitForSpawnSetupCompletion_Interrupted(t *testing.T) {

	setupDone := make(chan struct{})
	sigChan := make(chan os.Signal, 1)
	sigChan <- os.Interrupt

	err := waitForSpawnSetupCompletion(setupDone, sigChan, true)
	if err == nil {
		t.Fatal("expected interrupt error")
	}
	if !strings.Contains(err.Error(), "spawn interrupted") {
		t.Fatalf("error = %v, want interrupt context", err)
	}
}

func TestWaitForSpawnSetupCompletion_Completes(t *testing.T) {

	setupDone := make(chan struct{})
	close(setupDone)

	if err := waitForSpawnSetupCompletion(setupDone, make(chan os.Signal), true); err != nil {
		t.Fatalf("waitForSpawnSetupCompletion() error = %v, want nil", err)
	}
}

func TestSpawnSessionLogic(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	// Setup temp dir for projects
	tmpDir, err := os.MkdirTemp("", "ntm-test-projects")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Initialize global cfg (unexported in cli package, but accessible here)
	// Save/Restore to prevent side effects
	oldCfg := cfg
	oldJsonOutput := jsonOutput
	defer func() {
		cfg = oldCfg
		jsonOutput = oldJsonOutput
	}()

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	jsonOutput = true

	// Override templates to avoid dependency on actual agent binaries while
	// remaining compatible with explicit model overrides under test.
	cfg.Agents.Claude = testAgentCatCommandTemplate
	cfg.Agents.Codex = testAgentCatCommandTemplate
	cfg.Agents.Gemini = testAgentCatCommandTemplate

	// Unique session name
	sessionName := fmt.Sprintf("ntm-test-spawn-%d", time.Now().UnixNano())

	// Clean up session after test
	defer func() {
		_ = tmux.KillSession(sessionName)
	}()

	// Define agents
	agents := []FlatAgent{
		{Type: AgentTypeClaude, Index: 1, Model: "claude-3-5-sonnet-20241022"},
	}

	// Pre-create project directory to avoid interactive prompt
	projectDir := filepath.Join(tmpDir, sessionName)
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("failed to create project dir: %v", err)
	}

	// Execute spawn
	opts := SpawnOptions{
		Session:  sessionName,
		Agents:   agents,
		CCCount:  1,
		UserPane: true,
	}
	err = spawnSessionLogic(opts)
	if err != nil {
		t.Fatalf("spawnSessionLogic failed: %v", err)
	}

	// Validate session exists
	if !tmux.SessionExists(sessionName) {
		t.Errorf("session %s was not created", sessionName)
	}

	// Validate panes
	// Expected: 1 user pane + 1 claude pane = 2 panes
	panes, err := tmux.GetPanes(sessionName)
	if err != nil {
		t.Fatalf("failed to get panes: %v", err)
	}

	if len(panes) != 2 {
		t.Errorf("expected 2 panes, got %d", len(panes))
	}

	// Validate user pane and agent pane
	foundClaude := false
	for _, p := range panes {
		if p.Type == tmux.AgentClaude {
			foundClaude = true
			// Check title format: session__type_index_variant
			expectedTitle := fmt.Sprintf("%s__cc_1_claude-3-5-sonnet-20241022", sessionName)
			if p.Title != expectedTitle {
				t.Errorf("expected pane title %q, got %q", expectedTitle, p.Title)
			}
		}
	}

	if !foundClaude {
		t.Error("did not find Claude agent pane")
	}

	// Verify project directory creation
	if _, err := os.Stat(projectDir); os.IsNotExist(err) {
		t.Errorf("project directory %s was not created", projectDir)
	}
}

func TestAppendOllamaAgentSpecs(t *testing.T) {

	t.Run("no_agents_noop", func(t *testing.T) {
		var specs AgentSpecs
		model, err := appendOllamaAgentSpecs(&specs, 0, 0, "  codellama:latest  ")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if model != "codellama:latest" {
			t.Fatalf("model=%q, want %q", model, "codellama:latest")
		}
		if len(specs) != 0 {
			t.Fatalf("specs len=%d, want 0", len(specs))
		}
	})

	t.Run("local_count_appends_ollama_spec", func(t *testing.T) {
		var specs AgentSpecs
		model, err := appendOllamaAgentSpecs(&specs, 2, 0, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if model != "codellama:latest" {
			t.Fatalf("model=%q, want %q", model, "codellama:latest")
		}
		if len(specs) != 1 {
			t.Fatalf("specs len=%d, want 1", len(specs))
		}
		if specs[0].Type != AgentTypeOllama || specs[0].Count != 2 || specs[0].Model != "codellama:latest" {
			t.Fatalf("spec=%+v, want type=%q count=2 model=%q", specs[0], AgentTypeOllama, "codellama:latest")
		}
	})

	t.Run("ollama_alias_appends_ollama_spec", func(t *testing.T) {
		var specs AgentSpecs
		model, err := appendOllamaAgentSpecs(&specs, 0, 3, "deepseek-coder:33b")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if model != "deepseek-coder:33b" {
			t.Fatalf("model=%q, want %q", model, "deepseek-coder:33b")
		}
		if len(specs) != 1 {
			t.Fatalf("specs len=%d, want 1", len(specs))
		}
		if specs[0].Type != AgentTypeOllama || specs[0].Count != 3 || specs[0].Model != "deepseek-coder:33b" {
			t.Fatalf("spec=%+v, want type=%q count=3 model=%q", specs[0], AgentTypeOllama, "deepseek-coder:33b")
		}
	})

	t.Run("cannot_use_local_and_ollama_together", func(t *testing.T) {
		var specs AgentSpecs
		if _, err := appendOllamaAgentSpecs(&specs, 1, 1, "codellama:latest"); err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("invalid_model_rejected", func(t *testing.T) {
		var specs AgentSpecs
		if _, err := appendOllamaAgentSpecs(&specs, 1, 0, "bad model!"); err == nil {
			t.Fatal("expected error, got nil")
		}
	})
}

func TestParseLocalFallbackProvider(t *testing.T) {

	testCases := []struct {
		name    string
		input   string
		want    AgentType
		wantErr bool
	}{
		{name: "default_empty", input: "", want: AgentTypeCodex},
		{name: "cod", input: "cod", want: AgentTypeCodex},
		{name: "codex", input: "codex", want: AgentTypeCodex},
		{name: "codex_cli", input: "codex_cli", want: AgentTypeCodex},
		{name: "codex_dash_cli", input: "codex-cli", want: AgentTypeCodex},
		{name: "openai_codex", input: "openai-codex", want: AgentTypeCodex},
		{name: "cc", input: "cc", want: AgentTypeClaude},
		{name: "claude", input: "claude", want: AgentTypeClaude},
		{name: "claude_code", input: "claude_code", want: AgentTypeClaude},
		{name: "claude_dash_code", input: "claude-code", want: AgentTypeClaude},
		{name: "gmi", input: "gmi", want: AgentTypeGemini},
		{name: "gemini", input: "gemini", want: AgentTypeGemini},
		{name: "gemini_cli", input: "gemini_cli", want: AgentTypeGemini},
		{name: "gemini_dash_cli", input: "gemini-cli", want: AgentTypeGemini},
		{name: "google_gemini", input: "google-gemini", want: AgentTypeGemini},
		{name: "mixed_case_spacing", input: "  CodEx-Cli  ", want: AgentTypeCodex},
		{name: "invalid", input: "ollama", wantErr: true},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseLocalFallbackProvider(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (provider=%q)", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("provider=%q => %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestHandleOllamaPreflightError_FallbackDisabled(t *testing.T) {

	opts := SpawnOptions{
		Agents: []FlatAgent{{Type: AgentTypeOllama, Index: 1, Model: "codellama:latest"}},
	}
	expectedErr := fmt.Errorf("connect failed")
	applied, msg, err := handleOllamaPreflightError(&opts, expectedErr)
	if applied {
		t.Fatal("expected fallback not applied")
	}
	if msg != "" {
		t.Fatalf("msg=%q, want empty", msg)
	}
	if err == nil || !strings.Contains(err.Error(), "connect failed") {
		t.Fatalf("unexpected err=%v", err)
	}
}

func TestHandleOllamaPreflightError_FallbackEnabledReindexesAndRecounts(t *testing.T) {

	opts := SpawnOptions{
		Agents: []FlatAgent{
			{Type: AgentTypeClaude, Index: 1, Model: "opus"},
			{Type: AgentTypeOllama, Index: 1, Model: "codellama:latest"},
			{Type: AgentTypeCodex, Index: 1, Model: "o3"},
			{Type: AgentTypeOllama, Index: 2, Model: "deepseek-coder:6.7b"},
		},
		LocalHost:             "http://localhost:11434",
		LocalFallback:         true,
		LocalFallbackProvider: AgentTypeCodex,
		CCCount:               1,
		CodCount:              1,
		GmiCount:              0,
		CursorCount:           0,
		WindsurfCount:         0,
		AiderCount:            0,
	}

	applied, msg, err := handleOllamaPreflightError(&opts, fmt.Errorf("failed to connect to Ollama"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !applied {
		t.Fatal("expected fallback to be applied")
	}
	if !strings.Contains(msg, "falling back 2 local agent(s) to cod") {
		t.Fatalf("unexpected message: %q", msg)
	}
	if opts.LocalHost != "" {
		t.Fatalf("LocalHost=%q, want empty", opts.LocalHost)
	}

	if len(opts.Agents) != 4 {
		t.Fatalf("agents len=%d, want 4", len(opts.Agents))
	}
	if opts.Agents[1].Type != AgentTypeCodex || opts.Agents[1].Index != 1 || opts.Agents[1].Model != "" {
		t.Fatalf("agent[1]=%+v, want codex index=1 empty model", opts.Agents[1])
	}
	if opts.Agents[2].Type != AgentTypeCodex || opts.Agents[2].Index != 2 {
		t.Fatalf("agent[2]=%+v, want codex index=2", opts.Agents[2])
	}
	if opts.Agents[3].Type != AgentTypeCodex || opts.Agents[3].Index != 3 || opts.Agents[3].Model != "" {
		t.Fatalf("agent[3]=%+v, want codex index=3 empty model", opts.Agents[3])
	}

	if opts.CCCount != 1 || opts.CodCount != 3 || opts.GmiCount != 0 {
		t.Fatalf("counts cc=%d cod=%d gmi=%d, want 1/3/0", opts.CCCount, opts.CodCount, opts.GmiCount)
	}
}

func TestHandleOllamaPreflightError_NoOllamaAgentsStillFails(t *testing.T) {

	opts := SpawnOptions{
		Agents:                []FlatAgent{{Type: AgentTypeClaude, Index: 1, Model: "sonnet"}},
		LocalFallback:         true,
		LocalFallbackProvider: AgentTypeCodex,
	}

	applied, msg, err := handleOllamaPreflightError(&opts, fmt.Errorf("failed to connect to Ollama"))
	if applied {
		t.Fatal("expected fallback not applied")
	}
	if msg != "" {
		t.Fatalf("msg=%q, want empty", msg)
	}
	if err == nil || !strings.Contains(err.Error(), "failed to connect to Ollama") {
		t.Fatalf("unexpected err=%v", err)
	}
}

func withStdinInput(t *testing.T, input string, fn func()) {
	t.Helper()

	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	if _, err := w.WriteString(input); err != nil {
		t.Fatalf("failed to write stdin input: %v", err)
	}
	_ = w.Close()
	os.Stdin = r
	defer func() {
		os.Stdin = oldStdin
		_ = r.Close()
	}()

	fn()
}

func TestPreflightOllamaSpawn_ModelPresent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{
						"name":   "codellama:latest",
						"size":   0,
						"digest": "sha256:deadbeef",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	oldJSON := jsonOutput
	defer func() { jsonOutput = oldJSON }()
	jsonOutput = true

	host, err := preflightOllamaSpawn(SpawnOptions{
		Agents:     []FlatAgent{{Type: AgentTypeOllama, Index: 1, Model: "codellama:latest"}},
		LocalHost:  server.URL,
		LocalModel: "codellama:latest",
	})
	if err != nil {
		t.Fatalf("preflightOllamaSpawn failed: %v", err)
	}
	if host != strings.TrimSuffix(server.URL, "/") {
		t.Fatalf("host=%q, want %q", host, strings.TrimSuffix(server.URL, "/"))
	}
}

func TestPreflightOllamaSpawn_MissingModel_JSONModeErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{
						"name": "llama3:latest",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	oldJSON := jsonOutput
	defer func() { jsonOutput = oldJSON }()
	jsonOutput = true

	_, err := preflightOllamaSpawn(SpawnOptions{
		Agents:    []FlatAgent{{Type: AgentTypeOllama, Index: 1, Model: "codellama:latest"}},
		LocalHost: server.URL,
	})
	if err == nil {
		t.Fatal("expected missing-model error")
	}
	if !strings.Contains(err.Error(), "not found at") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPreflightOllamaSpawn_MissingModel_TextModePullsOnConfirm(t *testing.T) {
	var pullCalled atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []map[string]any{}})
		case "/api/pull":
			pullCalled.Store(true)
			flusher, _ := w.(http.Flusher)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "pulling"})
			flusher.Flush()
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success"})
			flusher.Flush()
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	oldJSON := jsonOutput
	defer func() { jsonOutput = oldJSON }()
	jsonOutput = false

	withStdinInput(t, "y\n", func() {
		host, err := preflightOllamaSpawn(SpawnOptions{
			Agents:    []FlatAgent{{Type: AgentTypeOllama, Index: 1, Model: "deepseek-coder:6.7b"}},
			LocalHost: server.URL,
		})
		if err != nil {
			t.Fatalf("preflightOllamaSpawn failed: %v", err)
		}
		if host != strings.TrimSuffix(server.URL, "/") {
			t.Fatalf("host=%q, want %q", host, strings.TrimSuffix(server.URL, "/"))
		}
	})

	if !pullCalled.Load() {
		t.Fatal("expected /api/pull to be called after confirmation")
	}
}

func TestPreflightOllamaSpawn_MissingModel_TextModeDecline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	oldJSON := jsonOutput
	defer func() { jsonOutput = oldJSON }()
	jsonOutput = false

	withStdinInput(t, "n\n", func() {
		_, err := preflightOllamaSpawn(SpawnOptions{
			Agents:    []FlatAgent{{Type: AgentTypeOllama, Index: 1, Model: "deepseek-coder:6.7b"}},
			LocalHost: server.URL,
		})
		if err == nil {
			t.Fatal("expected decline error")
		}
		if !strings.Contains(err.Error(), "not found (try: ollama pull") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestSpawnSessionLogic_Ollama(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	// Setup temp dir for projects
	tmpDir, err := os.MkdirTemp("", "ntm-test-projects")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Mock Ollama server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{
						"name":        "codellama:latest",
						"size":        0,
						"digest":      "sha256:deadbeef",
						"modified_at": time.Now().UTC().Format(time.RFC3339),
						"details": map[string]any{
							"format": "gguf",
							"family": "llama",
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// Initialize global cfg (unexported in cli package, but accessible here)
	// Save/Restore to prevent side effects
	oldCfg := cfg
	oldJsonOutput := jsonOutput
	defer func() {
		cfg = oldCfg
		jsonOutput = oldJsonOutput
	}()

	cfg = newTmuxIntegrationTestConfig(tmpDir)
	jsonOutput = true

	// Override templates to avoid dependency on actual agent binaries while
	// remaining compatible with explicit model overrides under test.
	cfg.Agents.Ollama = testAgentCatCommandTemplate

	// Unique session name
	sessionName := fmt.Sprintf("ntm-test-spawn-ollama-%d", time.Now().UnixNano())

	// Clean up session after test
	defer func() {
		_ = tmux.KillSession(sessionName)
	}()

	// Pre-create project directory to avoid interactive prompt
	projectDir := filepath.Join(tmpDir, sessionName)
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("failed to create project dir: %v", err)
	}

	opts := SpawnOptions{
		Session:       sessionName,
		Agents:        []FlatAgent{{Type: AgentTypeOllama, Index: 1, Model: "codellama:latest"}},
		UserPane:      true,
		LocalHost:     server.URL,
		LocalModel:    "codellama:latest",
		CCCount:       0,
		CodCount:      0,
		GmiCount:      0,
		CursorCount:   0,
		WindsurfCount: 0,
		AiderCount:    0,
	}

	if err := spawnSessionLogic(opts); err != nil {
		t.Fatalf("spawnSessionLogic failed: %v", err)
	}

	if !tmux.SessionExists(sessionName) {
		t.Fatalf("session %s was not created", sessionName)
	}

	panes, err := tmux.GetPanes(sessionName)
	if err != nil {
		t.Fatalf("failed to get panes: %v", err)
	}
	if len(panes) != 2 {
		t.Fatalf("expected 2 panes, got %d", len(panes))
	}

	foundOllama := false
	for _, p := range panes {
		if p.Type.String() != "ollama" {
			continue
		}
		foundOllama = true
		expectedTitle := fmt.Sprintf("%s__ollama_1_codellama:latest", sessionName)
		if p.Title != expectedTitle {
			t.Errorf("expected pane title %q, got %q", expectedTitle, p.Title)
		}
	}
	if !foundOllama {
		t.Fatal("did not find Ollama agent pane")
	}

	if _, err := os.Stat(projectDir); os.IsNotExist(err) {
		t.Fatalf("project directory %s was not created", projectDir)
	}
}

// bd-3f53: Tests for getMemoryContext and formatMemoryContext

func TestFormatMemoryContext_Nil(t *testing.T) {

	result := formatMemoryContext(nil)
	if result != "" {
		t.Errorf("formatMemoryContext(nil) = %q, want empty string", result)
	}
}

func TestFormatMemoryContext_EmptyResult(t *testing.T) {

	result := formatMemoryContext(&cm.CLIContextResponse{
		Success:         true,
		Task:            "test task",
		RelevantBullets: []cm.CLIRule{},
		AntiPatterns:    []cm.CLIRule{},
	})
	if result != "" {
		t.Errorf("formatMemoryContext(empty) = %q, want empty string", result)
	}
}

func TestFormatMemoryContext_RulesOnly(t *testing.T) {

	resp := &cm.CLIContextResponse{
		Success: true,
		Task:    "test task",
		RelevantBullets: []cm.CLIRule{
			{ID: "b-8f3a2c", Content: "Always use structured logging with log/slog", Category: "best-practice"},
			{ID: "b-4e1d7b", Content: "Database migrations must be idempotent", Category: "database"},
		},
		AntiPatterns: []cm.CLIRule{},
	}

	result := formatMemoryContext(resp)

	// Check header
	if !strings.Contains(result, "# Project Memory from Past Sessions") {
		t.Error("missing main header")
	}

	// Check rules section
	if !strings.Contains(result, "## Key Rules for This Project") {
		t.Error("missing Key Rules section header")
	}

	// Check rule formatting
	if !strings.Contains(result, "[b-8f3a2c] Always use structured logging with log/slog") {
		t.Error("missing first rule")
	}
	if !strings.Contains(result, "[b-4e1d7b] Database migrations must be idempotent") {
		t.Error("missing second rule")
	}

	// Should NOT have anti-patterns section
	if strings.Contains(result, "## Anti-Patterns to Avoid") {
		t.Error("should not have Anti-Patterns section when empty")
	}
}

func TestFormatMemoryContext_AntiPatternsOnly(t *testing.T) {

	resp := &cm.CLIContextResponse{
		Success:         true,
		Task:            "test task",
		RelevantBullets: []cm.CLIRule{},
		AntiPatterns: []cm.CLIRule{
			{ID: "b-7d3e8c", Content: "Don't add backwards-compatibility shims", Category: "anti-pattern"},
		},
	}

	result := formatMemoryContext(resp)

	// Check header
	if !strings.Contains(result, "# Project Memory from Past Sessions") {
		t.Error("missing main header")
	}

	// Should NOT have rules section
	if strings.Contains(result, "## Key Rules for This Project") {
		t.Error("should not have Key Rules section when empty")
	}

	// Check anti-patterns section
	if !strings.Contains(result, "## Anti-Patterns to Avoid") {
		t.Error("missing Anti-Patterns section header")
	}
	if !strings.Contains(result, "[b-7d3e8c] Don't add backwards-compatibility shims") {
		t.Error("missing anti-pattern")
	}
}

func TestFormatMemoryContext_BothSections(t *testing.T) {

	resp := &cm.CLIContextResponse{
		Success: true,
		Task:    "test task",
		RelevantBullets: []cm.CLIRule{
			{ID: "b-rule1", Content: "Use Go 1.25 features", Category: "best-practice"},
		},
		AntiPatterns: []cm.CLIRule{
			{ID: "b-anti1", Content: "Avoid using deprecated APIs", Category: "anti-pattern"},
		},
	}

	result := formatMemoryContext(resp)

	// Check both sections present
	if !strings.Contains(result, "## Key Rules for This Project") {
		t.Error("missing Key Rules section")
	}
	if !strings.Contains(result, "## Anti-Patterns to Avoid") {
		t.Error("missing Anti-Patterns section")
	}

	// Check both items present
	if !strings.Contains(result, "[b-rule1]") {
		t.Error("missing rule ID")
	}
	if !strings.Contains(result, "[b-anti1]") {
		t.Error("missing anti-pattern ID")
	}

	// Check order: rules should come before anti-patterns
	rulesIdx := strings.Index(result, "## Key Rules")
	antiIdx := strings.Index(result, "## Anti-Patterns")
	if rulesIdx > antiIdx {
		t.Error("Key Rules should appear before Anti-Patterns")
	}
}

func TestGetMemoryContext_ConfigDisabled(t *testing.T) {

	// Save and restore global config
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	// Create config with CM memories disabled
	cfg = config.Default()
	cfg.SessionRecovery.IncludeCMMemories = false

	result := getMemoryContext("test-project", "test task")
	if result != "" {
		t.Errorf("getMemoryContext with disabled config = %q, want empty string", result)
	}
}

func TestGetMemoryContext_NilConfig(t *testing.T) {

	// Save and restore global config
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	cfg = nil

	result := getMemoryContext("test-project", "test task")
	if result != "" {
		t.Errorf("getMemoryContext with nil config = %q, want empty string", result)
	}
}

func TestGetMemoryContext_EmptyTask(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	// Save and restore global config
	oldCfg := cfg
	defer func() { cfg = oldCfg }()

	cfg = config.Default()
	cfg.SessionRecovery.IncludeCMMemories = true

	// This test verifies the function handles empty task gracefully
	// Even if CM is not installed, it should return empty string without error
	result := getMemoryContext("test-project", "")

	// Result should be empty (CM likely not installed in test environment)
	// but the function should not panic
	_ = result // Just verify no panic
}

func TestLegacySpawnTotalAgentCount_IncludesOllama(t *testing.T) {

	opts := SpawnOptions{
		CCCount:       1,
		CodCount:      2,
		GmiCount:      3,
		CursorCount:   4,
		WindsurfCount: 5,
		AiderCount:    6,
		OllamaCount:   7,
	}

	if got := legacySpawnTotalAgentCount(opts); got != 28 {
		t.Fatalf("legacySpawnTotalAgentCount() = %d, want 28", got)
	}
}

func TestSpawnHookCountEnv_IncludesOllama(t *testing.T) {

	env := spawnHookCountEnv(5, SpawnOptions{OllamaCount: 2, CursorCount: 3})
	if env["NTM_AGENT_COUNT_OLLAMA"] != "2" {
		t.Fatalf("NTM_AGENT_COUNT_OLLAMA = %q, want 2", env["NTM_AGENT_COUNT_OLLAMA"])
	}
	if env["NTM_AGENT_COUNT_TOTAL"] != "5" {
		t.Fatalf("NTM_AGENT_COUNT_TOTAL = %q, want 5", env["NTM_AGENT_COUNT_TOTAL"])
	}
}

func TestSpawnSessionCreatedEventFields_IncludeModernTypes(t *testing.T) {

	fields := spawnSessionCreatedEventFields(SpawnOptions{
		RecipeName:    "default",
		CCCount:       1,
		CursorCount:   2,
		WindsurfCount: 3,
		AiderCount:    4,
		OllamaCount:   5,
	}, "/tmp/project")

	if fields["agent_count"] != "15" {
		t.Fatalf("agent_count = %q, want 15", fields["agent_count"])
	}
	if fields["agent_cursor"] != "2" || fields["agent_windsurf"] != "3" || fields["agent_aider"] != "4" || fields["agent_ollama"] != "5" {
		t.Fatalf("spawnSessionCreatedEventFields() missing modern counts: %+v", fields)
	}
}

func TestNormalizeSpawnOptions_ExpandsLegacyCountsIncludingOllama(t *testing.T) {

	opts := SpawnOptions{
		CursorCount: 2,
		OllamaCount: 1,
	}

	normalizeSpawnOptions(&opts)

	if len(opts.Agents) != 3 {
		t.Fatalf("len(opts.Agents) = %d, want 3", len(opts.Agents))
	}
	if opts.CursorCount != 2 {
		t.Fatalf("CursorCount = %d, want 2", opts.CursorCount)
	}
	if opts.OllamaCount != 1 {
		t.Fatalf("OllamaCount = %d, want 1", opts.OllamaCount)
	}
	if opts.Agents[0].Type != AgentTypeCursor || opts.Agents[0].Index != 1 {
		t.Fatalf("agent[0] = %+v, want cursor_1", opts.Agents[0])
	}
	if opts.Agents[1].Type != AgentTypeCursor || opts.Agents[1].Index != 2 {
		t.Fatalf("agent[1] = %+v, want cursor_2", opts.Agents[1])
	}
	if opts.Agents[2].Type != AgentTypeOllama || opts.Agents[2].Index != 1 {
		t.Fatalf("agent[2] = %+v, want ollama_1", opts.Agents[2])
	}
}

func TestNormalizeSpawnOptions_RecomputesModernCountsFromAgents(t *testing.T) {

	opts := SpawnOptions{
		Agents: []FlatAgent{
			{Type: AgentTypeCursor, Index: 1},
			{Type: AgentTypeWindsurf, Index: 1},
			{Type: AgentTypeOllama, Index: 1},
			{Type: AgentTypeOllama, Index: 2},
		},
	}

	normalizeSpawnOptions(&opts)

	if opts.CCCount != 0 || opts.CodCount != 0 || opts.GmiCount != 0 {
		t.Fatalf("legacy cloud counts changed unexpectedly: cc=%d cod=%d gmi=%d", opts.CCCount, opts.CodCount, opts.GmiCount)
	}
	if opts.CursorCount != 1 {
		t.Fatalf("CursorCount = %d, want 1", opts.CursorCount)
	}
	if opts.WindsurfCount != 1 {
		t.Fatalf("WindsurfCount = %d, want 1", opts.WindsurfCount)
	}
	if opts.OllamaCount != 2 {
		t.Fatalf("OllamaCount = %d, want 2", opts.OllamaCount)
	}
}

func TestExpandProfileAgents_PersonaSetDrivesOrderAndType(t *testing.T) {
	// architect=claude, developer=codex, auditor=codex — order and per-persona
	// agent_type must be preserved, with the persona attached to each agent.
	profiles := []*persona.Persona{
		{Name: "architect", AgentType: "claude", Model: "opus"},
		{Name: "developer", AgentType: "codex", Model: "gpt-5.5"},
		{Name: "auditor", AgentType: "codex"},
	}

	agents, err := expandProfileAgents(profiles, nil)
	if err != nil {
		t.Fatalf("expandProfileAgents: unexpected error: %v", err)
	}
	if len(agents) != 3 {
		t.Fatalf("got %d agents, want 3", len(agents))
	}

	wantType := []AgentType{AgentTypeClaude, AgentTypeCodex, AgentTypeCodex}
	wantName := []string{"architect", "developer", "auditor"}
	wantIndex := []int{1, 1, 2} // per-type 1-based index
	for i, a := range agents {
		if a.Type != wantType[i] {
			t.Fatalf("agent[%d].Type = %q, want %q", i, a.Type, wantType[i])
		}
		if a.Persona == nil || a.Persona.Name != wantName[i] {
			t.Fatalf("agent[%d] persona = %v, want %q", i, a.Persona, wantName[i])
		}
		if a.Index != wantIndex[i] {
			t.Fatalf("agent[%d].Index = %d, want %d", i, a.Index, wantIndex[i])
		}
	}
	if agents[0].Model != "opus" || agents[1].Model != "gpt-5.5" {
		t.Fatalf("models not carried from personas: %q, %q", agents[0].Model, agents[1].Model)
	}
}

func TestExpandProfileAgents_SurvivesNormalizeSpawnOptions(t *testing.T) {
	// Regression guard: normalizeSpawnOptions -> populateSpawnAgentsFromCounts
	// must NOT regenerate Agents from the (zero) counts and strip the personas
	// off an already-expanded persona-driven agent list. recomputeSpawnAgentCounts
	// must then derive the counts from that list.
	profiles := []*persona.Persona{
		{Name: "architect", AgentType: "claude", Model: "opus"},
		{Name: "developer", AgentType: "codex"},
		{Name: "auditor", AgentType: "codex"},
	}
	expanded, err := expandProfileAgents(profiles, nil)
	if err != nil {
		t.Fatalf("expandProfileAgents: %v", err)
	}

	opts := SpawnOptions{Agents: expanded} // counts deliberately left at zero
	normalizeSpawnOptions(&opts)

	if len(opts.Agents) != 3 {
		t.Fatalf("agents were stripped by normalize: got %d, want 3", len(opts.Agents))
	}
	for i, want := range []string{"architect", "developer", "auditor"} {
		if opts.Agents[i].Persona == nil || opts.Agents[i].Persona.Name != want {
			t.Fatalf("agent[%d] persona lost after normalize: %+v", i, opts.Agents[i].Persona)
		}
	}
	if opts.CCCount != 1 || opts.CodCount != 2 {
		t.Fatalf("counts not recomputed from expanded agents: cc=%d cod=%d, want cc=1 cod=2", opts.CCCount, opts.CodCount)
	}
}

func TestExpandProfileAgents_MatchingRequestedCountsSucceeds(t *testing.T) {
	// --cod=3 with a 3-codex persona set is consistent and must succeed.
	profiles := []*persona.Persona{
		{Name: "p1", AgentType: "codex"},
		{Name: "p2", AgentType: "codex"},
		{Name: "p3", AgentType: "codex"},
	}
	requested := AgentSpecs{{Type: AgentTypeCodex, Count: 3}}
	agents, err := expandProfileAgents(profiles, requested)
	if err != nil {
		t.Fatalf("expandProfileAgents: unexpected error: %v", err)
	}
	if len(agents) != 3 {
		t.Fatalf("got %d agents, want 3", len(agents))
	}
}

func TestExpandProfileAgents_CountMismatchFailsClosed(t *testing.T) {
	// --cod=3 but only 2 codex personas — must fail closed, not silently warn.
	profiles := []*persona.Persona{
		{Name: "p1", AgentType: "codex"},
		{Name: "p2", AgentType: "codex"},
	}
	requested := AgentSpecs{{Type: AgentTypeCodex, Count: 3}}
	_, err := expandProfileAgents(profiles, requested)
	if err == nil {
		t.Fatal("expected error for count mismatch, got nil")
	}
	if !strings.Contains(err.Error(), "cod") {
		t.Fatalf("error should mention the conflicting type: %v", err)
	}
}

func TestExpandProfileAgents_AgentTypeConflictFailsClosed(t *testing.T) {
	// --cod=3 but the set mixes a claude persona — agent_type conflict.
	profiles := []*persona.Persona{
		{Name: "architect", AgentType: "claude"},
		{Name: "developer", AgentType: "codex"},
		{Name: "auditor", AgentType: "codex"},
	}
	requested := AgentSpecs{{Type: AgentTypeCodex, Count: 3}}
	_, err := expandProfileAgents(profiles, requested)
	if err == nil {
		t.Fatal("expected error for agent_type conflict, got nil")
	}
}

func TestExpandProfileAgents_EmptyReturnsNil(t *testing.T) {
	agents, err := expandProfileAgents(nil, nil)
	if err != nil || agents != nil {
		t.Fatalf("expandProfileAgents(nil,nil) = (%v, %v), want (nil, nil)", agents, err)
	}
}

func TestSortPanesForAssignment_DeterministicOrder(t *testing.T) {
	// Panes returned out of order (and across two windows) must sort to a
	// stable (window, index) order so persona→pane mapping is reproducible.
	panes := []tmux.Pane{
		{ID: "%3", Index: 2, WindowIndex: 0},
		{ID: "%1", Index: 0, WindowIndex: 0},
		{ID: "%5", Index: 0, WindowIndex: 1},
		{ID: "%2", Index: 1, WindowIndex: 0},
	}
	sortPanesForAssignment(panes)
	wantIDs := []string{"%1", "%2", "%3", "%5"}
	for i, p := range panes {
		if p.ID != wantIDs[i] {
			t.Fatalf("panes[%d].ID = %q, want %q (order=%v)", i, p.ID, wantIDs[i], panes)
		}
	}
}

func TestValidateProfileAgentDistribution(t *testing.T) {
	tests := []struct {
		name      string
		persona   map[AgentType]int
		requested map[AgentType]int
		wantErr   bool
	}{
		{"exact match", map[AgentType]int{AgentTypeCodex: 3}, map[AgentType]int{AgentTypeCodex: 3}, false},
		{"count mismatch", map[AgentType]int{AgentTypeCodex: 2}, map[AgentType]int{AgentTypeCodex: 3}, true},
		{"type missing in request", map[AgentType]int{AgentTypeClaude: 1, AgentTypeCodex: 2}, map[AgentType]int{AgentTypeCodex: 3}, true},
		{"type missing in persona", map[AgentType]int{AgentTypeCodex: 3}, map[AgentType]int{AgentTypeClaude: 1, AgentTypeCodex: 3}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProfileAgentDistribution(tc.persona, tc.requested)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateProfileAgentDistribution err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestWizardAgentSpecs_IncludesModernTypes(t *testing.T) {

	specs := wizardAgentSpecs(SpawnWizardResult{
		CCCount:       1,
		CursorCount:   2,
		WindsurfCount: 1,
		AiderCount:    1,
		OllamaCount:   3,
	})

	if len(specs) != 5 {
		t.Fatalf("len(specs) = %d, want 5", len(specs))
	}
	if specs[0] != (AgentSpec{Type: AgentTypeClaude, Count: 1}) {
		t.Fatalf("specs[0] = %+v, want Claude x1", specs[0])
	}
	if specs[1] != (AgentSpec{Type: AgentTypeCursor, Count: 2}) {
		t.Fatalf("specs[1] = %+v, want Cursor x2", specs[1])
	}
	if specs[2] != (AgentSpec{Type: AgentTypeWindsurf, Count: 1}) {
		t.Fatalf("specs[2] = %+v, want Windsurf x1", specs[2])
	}
	if specs[3] != (AgentSpec{Type: AgentTypeAider, Count: 1}) {
		t.Fatalf("specs[3] = %+v, want Aider x1", specs[3])
	}
	if specs[4] != (AgentSpec{Type: AgentTypeOllama, Count: 3}) {
		t.Fatalf("specs[4] = %+v, want Ollama x3", specs[4])
	}
}

func TestSpawnWizardResultFromCounts_IncludesModernTypes(t *testing.T) {

	result := spawnWizardResultFromCounts(map[string]int{
		"cc":       1,
		"cursor":   2,
		"windsurf": 3,
		"aider":    4,
		"ollama":   5,
	})

	if result.CCCount != 1 || result.CursorCount != 2 || result.WindsurfCount != 3 || result.AiderCount != 4 || result.OllamaCount != 5 {
		t.Fatalf("spawnWizardResultFromCounts() = %+v", result)
	}
}

func TestFormatWizardAgentCountSummary_IncludesModernTypes(t *testing.T) {

	got := formatWizardAgentCountSummary(map[string]int{
		"cc":       1,
		"cursor":   2,
		"windsurf": 1,
		"aider":    1,
		"ollama":   3,
	})
	want := "cc:1 cursor:2 windsurf:1 aider:1 ollama:3"
	if got != want {
		t.Fatalf("formatWizardAgentCountSummary() = %q, want %q", got, want)
	}
	if got := formatWizardAgentCountSummary(nil); got != "no agents" {
		t.Fatalf("formatWizardAgentCountSummary(nil) = %q, want %q", got, "no agents")
	}
}

func TestWizardLaunchAgentSpecs_ManualWizardKeepsCounts(t *testing.T) {

	specs := wizardLaunchAgentSpecs(SpawnWizardResult{
		CCCount:       1,
		CursorCount:   2,
		WindsurfCount: 1,
	})

	if len(specs) != 3 {
		t.Fatalf("len(specs) = %d, want 3", len(specs))
	}
	if specs[0] != (AgentSpec{Type: AgentTypeClaude, Count: 1}) {
		t.Fatalf("specs[0] = %+v, want Claude x1", specs[0])
	}
	if specs[1] != (AgentSpec{Type: AgentTypeCursor, Count: 2}) {
		t.Fatalf("specs[1] = %+v, want Cursor x2", specs[1])
	}
	if specs[2] != (AgentSpec{Type: AgentTypeWindsurf, Count: 1}) {
		t.Fatalf("specs[2] = %+v, want Windsurf x1", specs[2])
	}
}

func TestWizardLaunchAgentSpecs_RecipeAndTemplateSelectionsDeferCounts(t *testing.T) {

	if specs := wizardLaunchAgentSpecs(SpawnWizardResult{CCCount: 2, Recipe: "review-team"}); len(specs) != 0 {
		t.Fatalf("recipe selection specs = %+v, want empty", specs)
	}
	if specs := wizardLaunchAgentSpecs(SpawnWizardResult{CodCount: 1, Template: "red-green"}); len(specs) != 0 {
		t.Fatalf("template selection specs = %+v, want empty", specs)
	}
	if !wizardDeferredSelection(SpawnWizardResult{Recipe: "review-team"}) {
		t.Fatal("wizardDeferredSelection(recipe) = false, want true")
	}
	if !wizardDeferredSelection(SpawnWizardResult{Template: "red-green"}) {
		t.Fatal("wizardDeferredSelection(template) = false, want true")
	}
	if wizardDeferredSelection(SpawnWizardResult{CCCount: 1}) {
		t.Fatal("wizardDeferredSelection(manual) = true, want false")
	}
}

// fakeWorktreeLookup returns a fixed result per agent name and records the
// names it was asked for.
type fakeWorktreeLookup struct {
	results map[string]*worktrees.WorktreeInfo
	err     error
	asked   []string
}

func (f *fakeWorktreeLookup) GetWorktreeForAgent(agentName string) (*worktrees.WorktreeInfo, error) {
	f.asked = append(f.asked, agentName)
	if f.err != nil {
		return nil, f.err
	}
	return f.results[agentName], nil
}

func TestAgentWorkDir_FallbackAndNamedWorktree(t *testing.T) {
	const main = "/proj/main"
	agent := FlatAgent{Type: AgentTypeClaude, Index: 1}
	created := &worktrees.WorktreeInfo{Path: "/proj/wt/cc_1", Created: true}
	cases := []struct {
		name         string
		useWorktrees bool
		lookup       *fakeWorktreeLookup
		worktreeName string
		want         string
		wantAsked    string
	}{
		{name: "created worktree", useWorktrees: true, lookup: &fakeWorktreeLookup{results: map[string]*worktrees.WorktreeInfo{"cc_1": created}}, want: created.Path, wantAsked: "cc_1"},
		{name: "lookup error falls back", useWorktrees: true, lookup: &fakeWorktreeLookup{err: fmt.Errorf("no worktree")}, want: main, wantAsked: "cc_1"},
		{name: "worktree with an error falls back", useWorktrees: true, lookup: &fakeWorktreeLookup{results: map[string]*worktrees.WorktreeInfo{
			"cc_1": {Path: "/proj/wt/cc_1", Created: true, Error: "checkout failed"},
		}}, want: main, wantAsked: "cc_1"},
		{name: "worktree not created falls back", useWorktrees: true, lookup: &fakeWorktreeLookup{results: map[string]*worktrees.WorktreeInfo{
			"cc_1": {Path: "/proj/wt/cc_1"},
		}}, want: main, wantAsked: "cc_1"},
		{name: "named worktree", useWorktrees: true, worktreeName: "foo", lookup: &fakeWorktreeLookup{results: map[string]*worktrees.WorktreeInfo{
			"foo": {Path: "/proj/wt/foo", Created: true},
		}}, want: "/proj/wt/foo", wantAsked: "foo"},
		{name: "worktrees off", useWorktrees: false, lookup: &fakeWorktreeLookup{results: map[string]*worktrees.WorktreeInfo{"cc_1": created}}, want: main},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentWorkDir(main, tc.useWorktrees, tc.lookup, agent, tc.worktreeName); got != tc.want {
				t.Fatalf("agentWorkDir = %q, want %q", got, tc.want)
			}
			if asked := strings.Join(tc.lookup.asked, ","); asked != tc.wantAsked {
				t.Fatalf("lookup asked for %q, want %q", asked, tc.wantAsked)
			}
		})
	}
	if got := agentWorkDir(main, true, nil, agent, ""); got != main {
		t.Fatalf("no lookup: agentWorkDir = %q, want %q", got, main)
	}
}

// newCreateOnlyAgentMail answers health_check and ensure_project, and counts
// create_agent_identity calls. create decides what each of those gets.
func newCreateOnlyAgentMail(t *testing.T, create func(w http.ResponseWriter, r *http.Request)) *atomic.Int32 {
	t.Helper()
	creates := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if rpc.Params.Name == "create_agent_identity" {
			creates.Add(1)
			create(w, r)
			return
		}
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"id":1,"status":"ok"}}`)
	}))
	t.Cleanup(server.Close)

	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = config.Default()
	cfg.AgentMail.Enabled = true
	cfg.AgentMail.URL = server.URL + "/mcp/"
	cfg.AgentMail.Token = ""
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return creates
}

// spawn registers each pane before launch and again afterwards. After a
// timed-out create the server may still save the identity, so the later passes
// must not create another one (bd-019oo).
func TestSpawnDoesNotCreateAgainAfterATimedOutCreate(t *testing.T) {
	release := make(chan struct{})
	creates := newCreateOnlyAgentMail(t, func(_ http.ResponseWriter, r *http.Request) {
		select { // hang until ntm gives up
		case <-r.Context().Done():
		case <-release:
		}
	})
	// Cleanups run last first: this frees the handler before server.Close waits for it.
	t.Cleanup(func() { close(release) })
	savedTimeout := agentmail.CreateIdentityTimeout
	t.Cleanup(func() { agentmail.CreateIdentityTimeout = savedTimeout })
	agentmail.CreateIdentityTimeout = 100 * time.Millisecond

	dir := t.TempDir()
	const session = "slow-mail"
	first := spawnedAgentInfo{paneIndex: 1, paneID: "%901", paneTitle: "slow-mail__cc_1", agentType: "cc"}
	second := spawnedAgentInfo{paneIndex: 2, paneID: "%902", paneTitle: "slow-mail__cc_2", agentType: "cc"}

	if name := resolvePaneAgentMailName(dir, session, nil, first); name != "" {
		t.Fatalf("name before launch = %q, want none", name)
	}
	// Non-JSON spawn runs the whole-session pass twice.
	for pass := 1; pass <= 2; pass++ {
		status := registerSpawnedAgents(dir, session, []spawnedAgentInfo{first, second})
		if status == nil || status.AgentsFailed != 2 || status.AgentsRegistered != 0 {
			t.Fatalf("pass %d status = %+v, want 2 failed and 0 registered", pass, status)
		}
	}
	if got := creates.Load(); got != 2 {
		t.Fatalf("create_agent_identity calls = %d, want one for each pane (2)", got)
	}
}

// Only an unknown outcome is remembered. A create that came back with another
// error is tried again by a later pass.
func TestSpawnCreatesAgainAfterARefusedCreate(t *testing.T) {
	creates := newCreateOnlyAgentMail(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"refused"}}`)
	})
	dir := t.TempDir()
	pane := spawnedAgentInfo{paneIndex: 1, paneID: "%903", paneTitle: "refused__cc_1", agentType: "cc"}

	resolvePaneAgentMailName(dir, "refused", nil, pane)
	registerSpawnedAgents(dir, "refused", []spawnedAgentInfo{pane})

	if got := creates.Load(); got != 2 {
		t.Fatalf("create_agent_identity calls = %d, want 2", got)
	}
}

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
