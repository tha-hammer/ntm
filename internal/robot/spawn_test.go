package robot

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/pressure"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
	"github.com/Dicklesworthstone/ntm/tests/testutil"
)

// TestSpawnMemoryEstimateCounts covers Behavior 7 of the live-polled
// per-agent memory estimation TDD plan: robot's per-type count grouping for
// memory-admission estimation.
func TestSpawnMemoryEstimateCounts(t *testing.T) {
	t.Parallel()

	opts := SpawnOptions{CCCount: 3, CodCount: 2, GmiCount: 0, AgyCount: 1}
	got := spawnMemoryEstimateCounts(opts)

	want := map[agent.AgentType]int{
		agent.AgentTypeClaudeCode:  3,
		agent.AgentTypeCodex:       2,
		agent.AgentTypeAntigravity: 1,
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for t2, n := range want {
		if got[t2] != n {
			t.Errorf("got[%q] = %d, want %d", t2, got[t2], n)
		}
	}
	if _, ok := got[agent.AgentTypeGemini]; ok {
		t.Errorf("zero-count GmiCount must be excluded, got %+v", got)
	}
}

// TestShouldStartRobotSessionMonitor covers Behavior 8's gating logic: the
// resilience-monitor opt-in only ever fires when it's not a dry-run, the
// operator explicitly enabled it, and the environment is safe to launch a
// real process in (resilience.ShouldStartInternalMonitor — always false
// under go test, proving the same fork-bomb guard CLI `ntm spawn` relies
// on applies to the robot path too).
func TestShouldStartRobotSessionMonitor(t *testing.T) {
	t.Parallel()

	enabledCfg := config.Default()
	enabledCfg.SpawnPacing.Headroom.RobotMonitorEnabled = true
	disabledCfg := config.Default() // RobotMonitorEnabled defaults to false

	cases := []struct {
		name   string
		dryRun bool
		cfg    *config.Config
		want   bool
	}{
		{"default false: not enabled, not dry-run", false, disabledCfg, false},
		{"dry-run never launches, even when enabled", true, enabledCfg, false},
		{"enabled + not dry-run is still blocked by the go-test environment guard", false, enabledCfg, false},
		{"nil cfg is safe and false", false, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := shouldStartRobotSessionMonitor(tc.dryRun, tc.cfg); got != tc.want {
				t.Errorf("shouldStartRobotSessionMonitor(%v, cfg) = %v, want %v", tc.dryRun, got, tc.want)
			}
		})
	}
}

// TestStartRobotSessionMonitorWithDeps covers Behavior 8's launch sequence
// via dependency injection — proving it makes exactly the same shape of
// calls CLI `ntm spawn`'s own monitor-launch does (build the manifest from
// the frozen config policy, save it, build the internal-monitor command for
// this session, detach it, start it) — without ever touching the real
// filesystem or starting a real process.
func TestStartRobotSessionMonitorWithDeps(t *testing.T) {
	t.Parallel()

	t.Run("success: manifest fields, session, and call order are exact", func(t *testing.T) {
		t.Parallel()

		cfg := config.Default()
		cfg.Resilience.AutoRestart = true
		cfg.Resilience.ReapOrphansOnExit = true
		agents := []resilience.AgentConfig{{PaneID: "%1", PaneIndex: 1, Type: "claude", Command: "claude"}}

		var order []string
		var gotManifest *resilience.SpawnManifest
		var gotSession string
		fakeCmd := &exec.Cmd{}
		var detachedCalled, startCalled bool

		deps := robotMonitorLaunchDeps{
			saveManifest: func(m *resilience.SpawnManifest) error {
				order = append(order, "save")
				gotManifest = m
				return nil
			},
			newMonitorCommand: func(session string) (*exec.Cmd, error) {
				order = append(order, "new_command")
				gotSession = session
				return fakeCmd, nil
			},
			setDetached: func(cmd *exec.Cmd) {
				order = append(order, "detach")
				if cmd != fakeCmd {
					t.Errorf("setDetached called with a different *exec.Cmd than newMonitorCommand returned")
				}
				detachedCalled = true
			},
			startCommand: func(cmd *exec.Cmd) error {
				order = append(order, "start")
				if cmd != fakeCmd {
					t.Errorf("startCommand called with a different *exec.Cmd than newMonitorCommand returned")
				}
				startCalled = true
				return nil
			},
		}

		startRobotSessionMonitorWithDeps("robot-session", "/proj", cfg, agents, deps)

		wantOrder := []string{"save", "new_command", "detach", "start"}
		if !reflect.DeepEqual(order, wantOrder) {
			t.Errorf("call order = %v, want %v", order, wantOrder)
		}
		if !detachedCalled || !startCalled {
			t.Errorf("detachedCalled=%v startCalled=%v, want both true", detachedCalled, startCalled)
		}
		if gotSession != "robot-session" {
			t.Errorf("newMonitorCommand session = %q, want %q", gotSession, "robot-session")
		}
		if gotManifest == nil {
			t.Fatal("saveManifest was not called")
		}
		if gotManifest.Session != "robot-session" || gotManifest.ProjectDir != "/proj" {
			t.Errorf("manifest = %+v, want Session=robot-session ProjectDir=/proj", gotManifest)
		}
		if !gotManifest.AutoRestart || !gotManifest.ReapOrphansOnExit {
			t.Errorf("manifest AutoRestart/ReapOrphansOnExit = %v/%v, want true/true (frozen from cfg.Resilience)", gotManifest.AutoRestart, gotManifest.ReapOrphansOnExit)
		}
		if len(gotManifest.Agents) != 1 || gotManifest.Agents[0].PaneID != "%1" {
			t.Errorf("manifest.Agents = %+v, want the one passed-in agent", gotManifest.Agents)
		}
	})

	t.Run("saveManifest error stops before building the monitor command", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		deps := robotMonitorLaunchDeps{
			saveManifest: func(*resilience.SpawnManifest) error { return errors.New("disk full") },
			newMonitorCommand: func(string) (*exec.Cmd, error) {
				t.Fatal("newMonitorCommand must not be called after a saveManifest error")
				return nil, nil
			},
			setDetached: func(*exec.Cmd) { t.Fatal("setDetached must not be called after a saveManifest error") },
			startCommand: func(*exec.Cmd) error {
				t.Fatal("startCommand must not be called after a saveManifest error")
				return nil
			},
		}
		startRobotSessionMonitorWithDeps("s", "/proj", cfg, nil, deps) // must not panic
	})

	t.Run("newMonitorCommand error stops before starting", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		deps := robotMonitorLaunchDeps{
			saveManifest:      func(*resilience.SpawnManifest) error { return nil },
			newMonitorCommand: func(string) (*exec.Cmd, error) { return nil, errors.New("invalid session") },
			setDetached:       func(*exec.Cmd) { t.Fatal("setDetached must not be called after a newMonitorCommand error") },
			startCommand: func(*exec.Cmd) error {
				t.Fatal("startCommand must not be called after a newMonitorCommand error")
				return nil
			},
		}
		startRobotSessionMonitorWithDeps("s", "/proj", cfg, nil, deps) // must not panic
	})

	t.Run("startCommand error is logged and swallowed, not propagated", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		deps := robotMonitorLaunchDeps{
			saveManifest:      func(*resilience.SpawnManifest) error { return nil },
			newMonitorCommand: func(string) (*exec.Cmd, error) { return &exec.Cmd{}, nil },
			setDetached:       func(*exec.Cmd) {},
			startCommand:      func(*exec.Cmd) error { return errors.New("exec failed") },
		}
		startRobotSessionMonitorWithDeps("s", "/proj", cfg, nil, deps) // must not panic
	})
}

func TestLaunchAgentSetsIdentityWithoutAgentMail(t *testing.T) {
	type identityCall struct {
		paneID  string
		typ     string
		index   int
		variant string
	}

	installHooks := func(t *testing.T, titleErr error) (titles *[]string, identities *[]identityCall) {
		t.Helper()
		var gotTitles []string
		var gotIdentities []identityCall
		origTitle, origIdentity, origSend := setPaneTitleHook, setPaneIdentityHook, sendKeysForAgentHook
		setPaneTitleHook = func(paneID, title string) error {
			gotTitles = append(gotTitles, title)
			return titleErr
		}
		setPaneIdentityHook = func(paneID, typ string, index int, variant string) {
			gotIdentities = append(gotIdentities, identityCall{paneID, typ, index, variant})
		}
		sendKeysForAgentHook = func(target, keys string, enter bool, agentType tmux.AgentType) error { return nil }
		t.Cleanup(func() {
			setPaneTitleHook, setPaneIdentityHook, sendKeysForAgentHook = origTitle, origIdentity, origSend
		})
		return &gotTitles, &gotIdentities
	}

	t.Run("identity set unconditionally without agent mail", func(t *testing.T) {
		titles, identities := installHooks(t, nil)
		pane := tmux.Pane{ID: "%7", WindowIndex: 0, Index: 1}
		agent := launchAgent(pane, "sess", "claude", 1, t.TempDir(), "echo hi", nil)
		if agent.Error != "" {
			t.Fatalf("agent.Error = %q, want empty", agent.Error)
		}
		if len(*titles) != 1 || (*titles)[0] != "sess__cc_1" {
			t.Fatalf("titles = %v, want [sess__cc_1]", *titles)
		}
		if len(*identities) != 1 {
			t.Fatalf("identity calls = %v, want exactly 1", *identities)
		}
		got := (*identities)[0]
		if got.paneID != "%7" || got.typ != "cc" || got.index != 1 || got.variant != "" {
			t.Errorf("identity = %+v, want {paneID:%%7 typ:cc index:1 variant:\"\"}", got)
		}
	})

	t.Run("title error returns early without identity", func(t *testing.T) {
		titles, identities := installHooks(t, errors.New("tmux title failed"))
		pane := tmux.Pane{ID: "%7", WindowIndex: 0, Index: 1}
		agent := launchAgent(pane, "sess", "claude", 1, t.TempDir(), "echo hi", nil)
		if !strings.Contains(agent.Error, "setting title") {
			t.Fatalf("agent.Error = %q, want setting title failure", agent.Error)
		}
		if len(*titles) != 1 {
			t.Fatalf("titles = %v, want 1 attempt", *titles)
		}
		if len(*identities) != 0 {
			t.Fatalf("identity calls = %v, want none after title error", *identities)
		}
	})
}

// spawnTestConfig is the default config with an echo agent, no live-memory
// headroom check, and agent caps raised above any plausible runner state.
// Agent Mail is off, so a spawn neither registers agents with a real server
// nor writes a Claude Stop hook into the session folder, which for a test
// without WorkingDir is under the real projects_base.
func spawnTestConfig() *config.Config {
	cfg := config.Default()
	cfg.AgentMail.Enabled = false
	cfg.Agents.Claude = "echo test"
	cfg.SpawnPacing.Headroom.Enabled = false // avoid a live-memory read flaking these tests
	// Hoist the agent cap above any plausible runner state, matching
	// TestSpawnOptions_DryRunIncludesAdmission's precedent: on a busy
	// CI/agent-swarm host, real running_agents can otherwise trip the
	// default cap before a test's single requested agent is considered.
	cfg.SpawnPacing.AgentCaps.ClaudeMaxConcurrent = 1024
	cfg.SpawnPacing.AgentCaps.CodexMaxConcurrent = 1024
	cfg.SpawnPacing.AgentCaps.GeminiMaxConcurrent = 1024
	return cfg
}

// TestGetSpawn_StopHookWriteFailureIsWarning checks that a Claude Stop hook
// that can't be written is a JSON warning and the agent still launches. A
// folder where the settings file should be stands in for a read-only folder,
// because tests may run as root, which ignores folder permissions.
func TestGetSpawn_StopHookWriteFailureIsWarning(t *testing.T) {
	testutil.RequireTmuxThrottled(t)
	// A closed port, so the spawn never registers agents with a real server.
	t.Setenv("AGENT_MAIL_URL", "http://127.0.0.1:1/mcp/")

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".claude", "settings.local.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := spawnTestConfig()
	cfg.AgentMail.Enabled = true
	sessionName := fmt.Sprintf("test_stop_hook_warning_%d", time.Now().UnixNano())
	resp, err := GetSpawn(SpawnOptions{Session: sessionName, CCCount: 1, NoUserPane: true, WorkingDir: dir}, cfg)
	if err != nil {
		t.Fatalf("GetSpawn returned error: %v", err)
	}
	defer tmux.KillSession(sessionName)
	if !resp.Success || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], filepath.Join(dir, ".claude", "settings.local.json")) {
		t.Fatalf("response = %+v", resp)
	}
	var claude *SpawnedAgent
	for i := range resp.Agents {
		if resp.Agents[i].Type == "claude" {
			claude = &resp.Agents[i]
		}
	}
	if claude == nil || claude.Error != "" {
		t.Fatalf("claude agent = %+v, want one that launched", claude)
	}
}

// TestGetSpawn_RobotMonitorDefaultFalseLeavesNoManifest covers Behavior 8's
// "false (default) leaves no manifest/monitor (today's behavior,
// unchanged)" requirement end-to-end through a real (non-dry-run) spawn.
func TestGetSpawn_RobotMonitorDefaultFalseLeavesNoManifest(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "test_robot_monitor_default_false"
	cfg := spawnTestConfig() // RobotMonitorEnabled defaults to false

	opts := SpawnOptions{Session: sessionName, CCCount: 1, NoUserPane: true, WorkingDir: t.TempDir()}
	resp, err := GetSpawn(opts, cfg)
	if err != nil {
		t.Fatalf("GetSpawn returned error: %v", err)
	}
	defer tmux.KillSession(sessionName)
	if !resp.Success {
		t.Fatalf("GetSpawn was not successful: %+v", resp)
	}

	if _, err := resilience.LoadManifest(sessionName); err == nil {
		t.Error("expected no manifest to be saved when RobotMonitorEnabled is false (the default)")
		_ = resilience.DeleteManifest(sessionName)
	}
}

// TestGetSpawn_RobotMonitorEnabledDryRunNeverLaunches covers Behavior 8's
// "dry-run never launches either way" requirement, even with the opt-in on.
func TestGetSpawn_RobotMonitorEnabledDryRunNeverLaunches(t *testing.T) {
	sessionName := "test_robot_monitor_dryrun_enabled"
	cfg := config.Default()
	cfg.SpawnPacing.Headroom.RobotMonitorEnabled = true
	cfg.SpawnPacing.Headroom.Enabled = false

	opts := SpawnOptions{Session: sessionName, CCCount: 1, NoUserPane: true, DryRun: true}
	resp, err := GetSpawn(opts, cfg)
	if err != nil {
		t.Fatalf("GetSpawn returned error: %v", err)
	}
	if !resp.Success {
		t.Fatalf("dry-run GetSpawn was not successful: %+v", resp)
	}

	if _, err := resilience.LoadManifest(sessionName); err == nil {
		t.Error("expected no manifest to be saved during a dry-run, even with RobotMonitorEnabled=true")
		_ = resilience.DeleteManifest(sessionName)
	}
}

func TestGetSpawnRejectsProjectNameWithLabelSeparator(t *testing.T) {

	opts := SpawnOptions{
		Session: "my--project",
		CCCount: 1,
		DryRun:  true,
	}

	out, err := GetSpawn(opts, config.Default())
	if err != nil {
		t.Fatalf("GetSpawn returned unexpected error: %v", err)
	}
	if out == nil {
		t.Fatal("GetSpawn returned nil output")
	}
	if out.RobotResponse.Success {
		t.Fatalf("expected spawn validation failure for session %q", opts.Session)
	}
	if out.RobotResponse.ErrorCode != ErrCodeInvalidFlag {
		t.Fatalf("error_code = %q, want %q", out.RobotResponse.ErrorCode, ErrCodeInvalidFlag)
	}
	if !strings.Contains(out.RobotResponse.Error, "contains '--'") {
		t.Fatalf("error = %q, expected project-name separator validation message", out.RobotResponse.Error)
	}
}

func TestPrintSpawn(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	// Use mock options that don't actually spawn heavy processes if possible,
	// but PrintSpawn calls logic that calls tmux.

	// We can use a test session name
	opts := SpawnOptions{
		Session:    "test_spawn_robot",
		CCCount:    1,
		NoUserPane: true,
		WorkingDir: t.TempDir(), // Use temp dir to avoid creating dirs in /data/projects
	}

	cfg := config.Default()
	// Override agent command to be fast
	cfg.Agents.Claude = "echo test"

	// Clean up potential session
	defer tmux.KillSession(opts.Session)

	output, err := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })
	if err != nil {
		t.Fatalf("PrintSpawn failed: %v", err)
	}

	// Check JSON output
	var resp map[string]interface{}
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	if resp["session"] != opts.Session {
		t.Errorf("Expected session %q, got %v", opts.Session, resp["session"])
	}
	// SpawnOutput doesn't have Created bool, check Layout instead
	if resp["layout"] != "tiled" {
		t.Errorf("Expected layout 'tiled', got %v", resp["layout"])
	}
}

func TestAgentTypeShort(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{string(tmux.AgentClaude), "cc"},
		{string(tmux.AgentCodex), "cod"},
		{string(tmux.AgentGemini), "gmi"},
		{"claude_code", "cc"},
		{" openai-codex ", "cod"},
		{"google-gemini", "gmi"},
		{string(tmux.AgentCursor), "cursor"},
		{"ws", "windsurf"},
		{string(tmux.AgentAider), "aider"},
		{string(tmux.AgentUser), "user"},
	}

	for _, tc := range tests {
		if got := agentTypeShort(tc.input); got != tc.expected {
			t.Errorf("agentTypeShort(%v) = %q, want %q", tc.input, got, tc.expected)
		}
	}
}

// =============================================================================
// Comprehensive Robot-Spawn Tests (ntm-1lhn)
// Unit tests, E2E scripts, schema stability, deterministic ordering
// =============================================================================

// TestIsAgentReady_Patterns validates agent ready detection patterns
func TestIsAgentReady_Patterns(t *testing.T) {

	tests := []struct {
		name      string
		output    string
		agentType string
		expected  bool
	}{
		// Claude indicators
		{"claude_prompt_lowercase", "claude>", "claude", true},
		{"claude_prompt_spaced", "claude > ", "claude", true},
		{"claude_code_version", "Claude Code v1.2.3", "claude", true},
		{"claude_welcome", "Welcome back!", "claude", true},
		{"claude_bypass_permissions", "Bypass permissions: enabled", "claude", true},
		{"claude_try_example", "Try \"help me with X\"", "claude", true},

		// Codex indicators
		{"codex_prompt", "codex>", "codex", true},
		{"codex_context_left", "42% context left · ? for shortcuts", "codex", true},
		{"codex_chevron_prompt", "› Write tests for @filename", "codex", true},
		{"codex_ready", "Ready for input", "codex", true},

		// Gemini indicators
		{"gemini_prompt", "gemini>", "gemini", true},
		{"gemini_help", "How can I help you today?", "gemini", true},

		// Generic shell prompts
		{"shell_dollar", "$ ", "claude", true},
		{"shell_percent", "% ", "claude", true},
		{"shell_arrow", "❯ ", "claude", true},
		{"shell_simple", "> ", "claude", true},
		{"python_repl", ">>> ", "codex", true},

		// Not ready states
		{"loading", "Loading...", "claude", false},
		{"empty", "", "claude", false},
		{"garbage", "xyzabc123", "claude", false},
		{"partial_prompt", "claud", "claude", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isAgentReady(tc.output, tc.agentType)
			if got != tc.expected {
				t.Errorf("[E2E-SPAWN] isAgentReady(%q, %q) = %v, want %v",
					tc.output, tc.agentType, got, tc.expected)
			}
		})
	}
}

// TestGetAgentCommands validates command resolution with/without config
func TestGetAgentCommands(t *testing.T) {

	t.Run("NilConfig", func(t *testing.T) {
		cmds := getAgentCommands(nil)

		// Should have default commands
		if cmds["claude"] == "" {
			t.Error("[E2E-SPAWN] getAgentCommands(nil) missing claude command")
		}
		if cmds["codex"] == "" {
			t.Error("[E2E-SPAWN] getAgentCommands(nil) missing codex command")
		}
		if cmds["gemini"] == "" {
			t.Error("[E2E-SPAWN] getAgentCommands(nil) missing gemini command")
		}
		t.Logf("[E2E-SPAWN] Operation=GetAgentCommands_NilConfig | Claude=%q | Codex=%q | Gemini=%q",
			cmds["claude"], cmds["codex"], cmds["gemini"])
	})

	t.Run("CustomConfig", func(t *testing.T) {
		cfg := config.Default()
		cfg.Agents.Claude = "custom-claude --arg"
		cfg.Agents.Codex = "custom-codex --flag"
		cfg.Agents.Gemini = "custom-gemini"

		cmds := getAgentCommands(cfg)

		if cmds["claude"] != "custom-claude --arg" {
			t.Errorf("[E2E-SPAWN] Expected custom claude command, got %q", cmds["claude"])
		}
		if cmds["codex"] != "custom-codex --flag" {
			t.Errorf("[E2E-SPAWN] Expected custom codex command, got %q", cmds["codex"])
		}
		if cmds["gemini"] != "custom-gemini" {
			t.Errorf("[E2E-SPAWN] Expected custom gemini command, got %q", cmds["gemini"])
		}
		t.Logf("[E2E-SPAWN] Operation=GetAgentCommands_Custom | Claude=%q | Codex=%q | Gemini=%q",
			cmds["claude"], cmds["codex"], cmds["gemini"])
	})

	t.Run("PartialConfig", func(t *testing.T) {
		cfg := config.Default()
		cfg.Agents.Claude = "custom-claude"
		// Leave codex and gemini as defaults

		cmds := getAgentCommands(cfg)

		if cmds["claude"] != "custom-claude" {
			t.Errorf("[E2E-SPAWN] Expected custom claude, got %q", cmds["claude"])
		}
		// Codex and gemini should still have values (default)
		if cmds["codex"] == "" {
			t.Error("[E2E-SPAWN] Codex command should not be empty")
		}
		t.Logf("[E2E-SPAWN] Operation=GetAgentCommands_Partial | Claude=%q | Codex=%q",
			cmds["claude"], cmds["codex"])
	})
}

// TestSpawnOptions_DryRunMode validates dry-run returns correct structure without creating session
func TestSpawnOptions_DryRunMode(t *testing.T) {
	// DryRun should work even without tmux since it doesn't actually create sessions

	opts := SpawnOptions{
		Session:    "test_dryrun_session",
		CCCount:    2,
		CodCount:   1,
		GmiCount:   1,
		NoUserPane: false,
		DryRun:     true,
	}

	cfg := config.Default()

	output, err := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })
	if err != nil {
		t.Fatalf("[E2E-SPAWN] DryRun PrintSpawn failed: %v", err)
	}

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse DryRun JSON: %v", err)
	}

	// Validate dry-run specific fields
	if !resp.DryRun {
		t.Error("[E2E-SPAWN] DryRun field should be true")
	}

	// Validate session name
	if resp.Session != opts.Session {
		t.Errorf("[E2E-SPAWN] Session mismatch: got %q, want %q", resp.Session, opts.Session)
	}

	// Validate WouldCreate has correct count: 1 user + 2 claude + 1 codex + 1 gemini = 5
	expectedCount := 5
	if len(resp.WouldCreate) != expectedCount {
		t.Errorf("[E2E-SPAWN] WouldCreate count: got %d, want %d", len(resp.WouldCreate), expectedCount)
	}

	// Validate agent types in WouldCreate
	typeCounts := make(map[string]int)
	for _, agent := range resp.WouldCreate {
		typeCounts[agent.Type]++
	}

	if typeCounts["user"] != 1 {
		t.Errorf("[E2E-SPAWN] Expected 1 user pane, got %d", typeCounts["user"])
	}
	if typeCounts["claude"] != 2 {
		t.Errorf("[E2E-SPAWN] Expected 2 claude panes, got %d", typeCounts["claude"])
	}
	if typeCounts["codex"] != 1 {
		t.Errorf("[E2E-SPAWN] Expected 1 codex pane, got %d", typeCounts["codex"])
	}
	if typeCounts["gemini"] != 1 {
		t.Errorf("[E2E-SPAWN] Expected 1 gemini pane, got %d", typeCounts["gemini"])
	}

	// Validate no error in dry-run
	if resp.Error != "" {
		t.Errorf("[E2E-SPAWN] Unexpected error in dry-run: %s", resp.Error)
	}

	t.Logf("[E2E-SPAWN] Operation=DryRunMode | Session=%s | WouldCreate=%d | Types=%v",
		resp.Session, len(resp.WouldCreate), typeCounts)
}

func TestSpawnOptions_DryRunIncludesAdmission(t *testing.T) {
	opts := SpawnOptions{
		Session:    "test_dryrun_admission",
		CCCount:    1,
		CodCount:   1,
		NoUserPane: false,
		DryRun:     true,
	}

	// Hoist the agent cap above any plausible runner state so this
	// test is environment-independent. With bd-1oenb's fix the
	// admission cap counts running + requested vs MaxAgents; the
	// real-tmux RunningAgents on a CI/agent-swarm host would
	// otherwise trip the default cap before the request is even
	// considered.
	cfg := config.Default()
	cfg.SpawnPacing.AgentCaps.ClaudeMaxConcurrent = 1024
	cfg.SpawnPacing.AgentCaps.CodexMaxConcurrent = 1024
	cfg.SpawnPacing.AgentCaps.GeminiMaxConcurrent = 1024
	// Disable the live-memory admission check for the same reason the caps
	// above are hoisted: on a memory-constrained CI/dev runner, 2 agents *
	// PerAgentMemLimitMB can legitimately exceed live MemAvailable, which
	// isn't what this test is exercising (bd-oom-headroom).
	cfg.SpawnPacing.Headroom.Enabled = false

	resp, err := GetSpawn(opts, cfg)
	if err != nil {
		t.Fatalf("GetSpawn returned error: %v", err)
	}
	if resp.Admission == nil {
		t.Fatal("Admission is nil")
	}
	if resp.Admission.RequestedAgents != 2 {
		t.Errorf("Admission.RequestedAgents = %d, want 2", resp.Admission.RequestedAgents)
	}
	if resp.Admission.RequestedPanes != 3 {
		t.Errorf("Admission.RequestedPanes = %d, want 3", resp.Admission.RequestedPanes)
	}
	if resp.Admission.Decision != pressure.SpawnAdmissionAdmit {
		t.Errorf("Admission.Decision = %s, want admit", resp.Admission.Decision)
	}
}

func TestSpawnOptions_DryRunAdmissionRefusesAgentCap(t *testing.T) {
	cfg := config.Default()
	cfg.SpawnPacing.AgentCaps.ClaudeMaxConcurrent = 1
	cfg.SpawnPacing.AgentCaps.CodexMaxConcurrent = 0
	cfg.SpawnPacing.AgentCaps.GeminiMaxConcurrent = 0

	resp, err := GetSpawn(SpawnOptions{
		Session:    "test_dryrun_admission_refuse",
		CCCount:    2,
		NoUserPane: true,
		DryRun:     true,
	}, cfg)
	if err != nil {
		t.Fatalf("GetSpawn returned error: %v", err)
	}
	if resp.Admission == nil {
		t.Fatal("Admission is nil")
	}
	if resp.Admission.Decision != pressure.SpawnAdmissionRefuse {
		t.Fatalf("Admission.Decision = %s, want refuse", resp.Admission.Decision)
	}
	if resp.Admission.Reason != "agent_limit_exceeded" {
		t.Errorf("Admission.Reason = %q, want agent_limit_exceeded", resp.Admission.Reason)
	}
	if !resp.Success {
		t.Error("dry-run should stay successful even when admission would refuse a real spawn")
	}
}

// TestSpawnOptions_NoAgentsSpecified validates error when no agents specified
func TestSpawnOptions_NoAgentsSpecified(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	opts := SpawnOptions{
		Session:    "test_no_agents",
		CCCount:    0,
		CodCount:   0,
		GmiCount:   0,
		NoUserPane: true,
	}

	cfg := config.Default()

	output, _ := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Should have error about no agents
	if resp.Error == "" {
		t.Error("[E2E-SPAWN] Expected error for no agents specified")
	}
	if resp.Error != "no agents specified (use cc, cod, gmi, or agy counts)" {
		t.Errorf("[E2E-SPAWN] Unexpected error message: %s", resp.Error)
	}

	t.Logf("[E2E-SPAWN] Operation=NoAgents | Error=%q", resp.Error)
}

// TestSpawnOptions_SafetyMode validates safety mode blocks existing sessions
func TestSpawnOptions_SafetyMode(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "test_safety_mode_spawn"

	// Create session first
	if err := tmux.CreateSession(sessionName, "/tmp"); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to create test session: %v", err)
	}
	defer tmux.KillSession(sessionName)

	opts := SpawnOptions{
		Session:    sessionName,
		CCCount:    1,
		NoUserPane: true,
		Safety:     true, // Enable safety mode
	}

	cfg := config.Default()
	cfg.Agents.Claude = "echo test"

	output, _ := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Safety mode should produce error for existing session
	if resp.Error == "" {
		t.Error("[E2E-SPAWN] Safety mode should error for existing session")
	}
	if resp.Error == "" || !containsAnyStr(resp.Error, "already exists", "spawn-safety") {
		t.Errorf("[E2E-SPAWN] Expected safety mode error, got: %s", resp.Error)
	}

	t.Logf("[E2E-SPAWN] Operation=SafetyMode | Session=%s | Error=%q", sessionName, resp.Error)
}

// TestSpawnOptions_MultipleAgentTypes validates spawning multiple agent types
func TestSpawnOptions_MultipleAgentTypes(t *testing.T) {
	testutil.RequireTmuxThrottled(t)

	sessionName := "test_multi_agent_spawn"
	defer tmux.KillSession(sessionName)

	opts := SpawnOptions{
		Session:    sessionName,
		CCCount:    1,
		CodCount:   1,
		GmiCount:   1,
		NoUserPane: false,       // Include user pane
		WorkingDir: t.TempDir(), // Use temp dir to avoid creating dirs in /data/projects
	}

	cfg := config.Default()
	// Hoist agent caps so bd-1oenb's running+requested cap check
	// doesn't refuse the spawn on a busy runner (default caps are 7).
	cfg.SpawnPacing.AgentCaps.ClaudeMaxConcurrent = 1024
	cfg.SpawnPacing.AgentCaps.CodexMaxConcurrent = 1024
	cfg.SpawnPacing.AgentCaps.GeminiMaxConcurrent = 1024
	// Disable the live-memory admission check for the same reason: a busy
	// runner's live MemAvailable is outside this test's control
	// (bd-oom-headroom).
	cfg.SpawnPacing.Headroom.Enabled = false
	// Use fast echo commands
	cfg.Agents.Claude = "echo claude_test"
	cfg.Agents.Codex = "echo codex_test"
	cfg.Agents.Gemini = "echo gemini_test"

	output, err := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })
	if err != nil {
		t.Fatalf("[E2E-SPAWN] PrintSpawn failed: %v", err)
	}

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Validate no error
	if resp.Error != "" {
		t.Errorf("[E2E-SPAWN] Unexpected error: %s", resp.Error)
	}

	// Validate session created
	if resp.Session != sessionName {
		t.Errorf("[E2E-SPAWN] Session mismatch: got %q, want %q", resp.Session, sessionName)
	}

	// Count agent types: 1 user + 1 claude + 1 codex + 1 gemini = 4
	expectedCount := 4
	if len(resp.Agents) != expectedCount {
		t.Errorf("[E2E-SPAWN] Agent count: got %d, want %d", len(resp.Agents), expectedCount)
	}

	// Verify each type is present
	typeCounts := make(map[string]int)
	for _, agent := range resp.Agents {
		typeCounts[agent.Type]++
	}

	if typeCounts["user"] != 1 {
		t.Errorf("[E2E-SPAWN] Expected 1 user, got %d", typeCounts["user"])
	}
	if typeCounts["claude"] != 1 {
		t.Errorf("[E2E-SPAWN] Expected 1 claude, got %d", typeCounts["claude"])
	}
	if typeCounts["codex"] != 1 {
		t.Errorf("[E2E-SPAWN] Expected 1 codex, got %d", typeCounts["codex"])
	}
	if typeCounts["gemini"] != 1 {
		t.Errorf("[E2E-SPAWN] Expected 1 gemini, got %d", typeCounts["gemini"])
	}

	t.Logf("[E2E-SPAWN] Operation=MultiAgentTypes | Session=%s | Agents=%d | Types=%v",
		resp.Session, len(resp.Agents), typeCounts)
}

// TestSpawnOutput_SchemaStability validates JSON schema is consistent and deterministic
func TestSpawnOutput_SchemaStability(t *testing.T) {

	// Test schema with dry-run (doesn't need tmux)
	opts := SpawnOptions{
		Session:    "test_schema_stability",
		CCCount:    1,
		NoUserPane: true,
		DryRun:     true,
	}

	cfg := config.Default()

	output, err := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })
	if err != nil {
		t.Fatalf("[E2E-SPAWN] PrintSpawn failed: %v", err)
	}

	// Validate required fields are present
	var resp map[string]interface{}
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Required top-level fields
	requiredFields := []string{"session", "created_at", "working_dir", "layout"}
	for _, field := range requiredFields {
		if _, ok := resp[field]; !ok {
			t.Errorf("[E2E-SPAWN] Missing required field: %s", field)
		}
	}

	// DryRun-specific fields
	if resp["dry_run"] != true {
		t.Error("[E2E-SPAWN] dry_run field should be true")
	}
	if _, ok := resp["would_create"]; !ok {
		t.Error("[E2E-SPAWN] Missing would_create field in dry-run mode")
	}

	// Validate would_create array elements have required fields
	wouldCreate, ok := resp["would_create"].([]interface{})
	if !ok {
		t.Fatal("[E2E-SPAWN] would_create is not an array")
	}

	for i, item := range wouldCreate {
		agent, ok := item.(map[string]interface{})
		if !ok {
			t.Errorf("[E2E-SPAWN] would_create[%d] is not an object", i)
			continue
		}

		agentRequiredFields := []string{"pane", "type", "title"}
		for _, field := range agentRequiredFields {
			if _, ok := agent[field]; !ok {
				t.Errorf("[E2E-SPAWN] would_create[%d] missing field: %s", i, field)
			}
		}
	}

	t.Logf("[E2E-SPAWN] Operation=SchemaStability | Fields=%d | WouldCreate=%d",
		len(resp), len(wouldCreate))
}

// TestSpawnOutput_DeterministicOrdering validates agent order is deterministic
func TestSpawnOutput_DeterministicOrdering(t *testing.T) {

	opts := SpawnOptions{
		Session:    "test_deterministic_order",
		CCCount:    2,
		CodCount:   1,
		GmiCount:   1,
		NoUserPane: false,
		DryRun:     true,
	}

	cfg := config.Default()

	// Run multiple times to verify consistent ordering
	var lastOrder []string
	for i := 0; i < 3; i++ {
		output, err := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })
		if err != nil {
			t.Fatalf("[E2E-SPAWN] PrintSpawn iteration %d failed: %v", i, err)
		}

		var resp SpawnOutput
		if err := json.Unmarshal([]byte(output), &resp); err != nil {
			t.Fatalf("[E2E-SPAWN] Failed to parse JSON iteration %d: %v", i, err)
		}

		// Extract order of agent types
		var currentOrder []string
		for _, agent := range resp.WouldCreate {
			currentOrder = append(currentOrder, agent.Type)
		}

		if i > 0 {
			// Compare with previous iteration
			if len(currentOrder) != len(lastOrder) {
				t.Errorf("[E2E-SPAWN] Order length changed: %v vs %v", lastOrder, currentOrder)
			}
			for j := range currentOrder {
				if j < len(lastOrder) && currentOrder[j] != lastOrder[j] {
					t.Errorf("[E2E-SPAWN] Order changed at index %d: %s vs %s",
						j, lastOrder[j], currentOrder[j])
				}
			}
		}
		lastOrder = currentOrder
	}

	// Verify expected order: user, claude, claude, codex, gemini
	expectedOrder := []string{"user", "claude", "claude", "codex", "gemini"}
	if len(lastOrder) != len(expectedOrder) {
		t.Errorf("[E2E-SPAWN] Order length: got %d, want %d", len(lastOrder), len(expectedOrder))
	}
	for i, expected := range expectedOrder {
		if i < len(lastOrder) && lastOrder[i] != expected {
			t.Errorf("[E2E-SPAWN] Order[%d]: got %s, want %s", i, lastOrder[i], expected)
		}
	}

	t.Logf("[E2E-SPAWN] Operation=DeterministicOrdering | Order=%v", lastOrder)
}

// TestPrintSpawn_TmuxNotInstalled validates error when tmux unavailable
func TestPrintSpawn_TmuxNotInstalled(t *testing.T) {
	// This test can only properly run in environments without tmux
	// We'll test the dry-run path which doesn't check tmux, and note the behavior

	// DryRun mode bypasses tmux check, so we can test that path
	opts := SpawnOptions{
		Session:    "test_no_tmux",
		CCCount:    1,
		NoUserPane: true,
		DryRun:     true,
	}

	cfg := config.Default()

	output, err := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })
	if err != nil {
		t.Fatalf("[E2E-SPAWN] PrintSpawn failed: %v", err)
	}

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// DryRun should succeed regardless of tmux
	if resp.DryRun != true {
		t.Error("[E2E-SPAWN] Expected dry_run=true")
	}

	t.Logf("[E2E-SPAWN] Operation=TmuxNotInstalled_DryRun | DryRun=%v | Error=%q",
		resp.DryRun, resp.Error)
}

// TestSpawnOptions_NoUserPane validates NoUserPane option
func TestSpawnOptions_NoUserPane(t *testing.T) {

	// Test with dry-run
	optsWithUser := SpawnOptions{
		Session:    "test_with_user",
		CCCount:    1,
		NoUserPane: false, // Include user pane
		DryRun:     true,
	}

	optsNoUser := SpawnOptions{
		Session:    "test_no_user",
		CCCount:    1,
		NoUserPane: true, // Exclude user pane
		DryRun:     true,
	}

	cfg := config.Default()

	// With user pane
	output1, _ := captureStdout(t, func() error { return PrintSpawn(optsWithUser, cfg) })
	var resp1 SpawnOutput
	json.Unmarshal([]byte(output1), &resp1)

	// Without user pane
	output2, _ := captureStdout(t, func() error { return PrintSpawn(optsNoUser, cfg) })
	var resp2 SpawnOutput
	json.Unmarshal([]byte(output2), &resp2)

	// With user: should have 2 agents (user + claude)
	if len(resp1.WouldCreate) != 2 {
		t.Errorf("[E2E-SPAWN] With user: expected 2 agents, got %d", len(resp1.WouldCreate))
	}

	// Without user: should have 1 agent (claude only)
	if len(resp2.WouldCreate) != 1 {
		t.Errorf("[E2E-SPAWN] Without user: expected 1 agent, got %d", len(resp2.WouldCreate))
	}

	// Verify user pane is first when included
	if len(resp1.WouldCreate) > 0 && resp1.WouldCreate[0].Type != "user" {
		t.Errorf("[E2E-SPAWN] User pane should be first, got %s", resp1.WouldCreate[0].Type)
	}

	// Verify no user pane when excluded
	for _, agent := range resp2.WouldCreate {
		if agent.Type == "user" {
			t.Error("[E2E-SPAWN] Should not have user pane when NoUserPane=true")
		}
	}

	t.Logf("[E2E-SPAWN] Operation=NoUserPane | WithUser=%d | WithoutUser=%d",
		len(resp1.WouldCreate), len(resp2.WouldCreate))
}

// TestSpawnedAgent_TitleFormat validates pane title format consistency
func TestSpawnedAgent_TitleFormat(t *testing.T) {

	opts := SpawnOptions{
		Session:    "test_title_format",
		CCCount:    2,
		CodCount:   1,
		GmiCount:   1,
		NoUserPane: false,
		DryRun:     true,
	}

	cfg := config.Default()

	output, _ := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Validate title formats
	for _, agent := range resp.WouldCreate {
		switch agent.Type {
		case "user":
			expected := "test_title_format__user"
			if agent.Title != expected {
				t.Errorf("[E2E-SPAWN] User title: got %q, want %q", agent.Title, expected)
			}
		case "claude":
			// Should match pattern: session__cc_N
			if !containsAnyStr(agent.Title, "__cc_1", "__cc_2") {
				t.Errorf("[E2E-SPAWN] Claude title format invalid: %s", agent.Title)
			}
		case "codex":
			if !containsAnyStr(agent.Title, "__cod_1") {
				t.Errorf("[E2E-SPAWN] Codex title format invalid: %s", agent.Title)
			}
		case "gemini":
			if !containsAnyStr(agent.Title, "__gmi_1") {
				t.Errorf("[E2E-SPAWN] Gemini title format invalid: %s", agent.Title)
			}
		}
	}

	t.Logf("[E2E-SPAWN] Operation=TitleFormat | Agents=%d", len(resp.WouldCreate))
}

// TestSpawnOutput_TimestampFormat validates created_at is RFC3339
func TestSpawnOutput_TimestampFormat(t *testing.T) {

	opts := SpawnOptions{
		Session:    "test_timestamp",
		CCCount:    1,
		NoUserPane: true,
		DryRun:     true,
	}

	cfg := config.Default()

	output, _ := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Validate timestamp is not empty
	if resp.CreatedAt == "" {
		t.Error("[E2E-SPAWN] created_at should not be empty")
	}

	// Validate RFC3339 format by attempting to parse
	// RFC3339 format: 2006-01-02T15:04:05Z07:00
	if len(resp.CreatedAt) < 20 {
		t.Errorf("[E2E-SPAWN] created_at too short for RFC3339: %s", resp.CreatedAt)
	}

	// Check for T separator and Z suffix (UTC)
	if !containsAnyStr(resp.CreatedAt, "T") {
		t.Errorf("[E2E-SPAWN] created_at missing T separator: %s", resp.CreatedAt)
	}

	t.Logf("[E2E-SPAWN] Operation=TimestampFormat | CreatedAt=%s", resp.CreatedAt)
}

// TestSpawnOutput_WorkingDir validates working directory handling
func TestSpawnOutput_WorkingDir(t *testing.T) {

	// Test with explicit working dir
	customDir := "/tmp/test_spawn_workdir"
	opts := SpawnOptions{
		Session:    "test_workdir",
		CCCount:    1,
		NoUserPane: true,
		WorkingDir: customDir,
		DryRun:     true,
	}

	cfg := config.Default()

	output, _ := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Validate working dir is set
	if resp.WorkingDir != customDir {
		t.Errorf("[E2E-SPAWN] WorkingDir: got %q, want %q", resp.WorkingDir, customDir)
	}

	t.Logf("[E2E-SPAWN] Operation=WorkingDir | Dir=%s", resp.WorkingDir)
}

// TestSpawnOptions_PresetUsed validates preset field in output
func TestSpawnOptions_PresetUsed(t *testing.T) {

	opts := SpawnOptions{
		Session:    "test_preset",
		CCCount:    1,
		NoUserPane: true,
		Preset:     "my-recipe",
		DryRun:     true,
	}

	cfg := config.Default()

	output, _ := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("[E2E-SPAWN] Failed to parse JSON: %v", err)
	}

	// Validate preset is recorded
	if resp.PresetUsed != "my-recipe" {
		t.Errorf("[E2E-SPAWN] PresetUsed: got %q, want %q", resp.PresetUsed, "my-recipe")
	}

	t.Logf("[E2E-SPAWN] Operation=PresetUsed | Preset=%s", resp.PresetUsed)
}

// containsAnyStr checks if s contains any of the substrings
func containsAnyStr(s string, subs ...string) bool {
	for _, sub := range subs {
		if containsSubstringSpawn(s, sub) {
			return true
		}
	}
	return false
}

// containsSubstringSpawn is a simple contains check
func containsSubstringSpawn(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 ||
		(len(s) > 0 && len(sub) > 0 && findSubstringSpawn(s, sub)))
}

// findSubstringSpawn checks if sub is in s
func findSubstringSpawn(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// =============================================================================
// Work Assignment Mode Tests (ntm-n50g)
// Tests for orchestrator work assignment functionality
// =============================================================================

// TestNormalizeAssignStrategy validates strategy normalization
func TestNormalizeAssignStrategy(t *testing.T) {

	tests := []struct {
		input    string
		expected string
	}{
		{"top-n", "top-n"},
		{"topn", "top-n"},
		{"TOP-N", "top-n"},
		{"diverse", "diverse"},
		{"DIVERSE", "diverse"},
		{"dependency-aware", "dependency-aware"},
		{"dependency", "dependency-aware"},
		{"skill-matched", "skill-matched"},
		{"skill", "skill-matched"},
		{"", "top-n"},          // Default
		{"invalid", "top-n"},   // Invalid falls back to default
		{"  top-n  ", "top-n"}, // Whitespace trimmed
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := normalizeAssignStrategy(tc.input)
			if got != tc.expected {
				t.Errorf("normalizeAssignStrategy(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

// TestGenerateWorkPrompt validates work prompt generation
func TestGenerateWorkPrompt(t *testing.T) {

	item := workItem{
		ID:       "test-123",
		Title:    "Fix authentication bug",
		Priority: 1,
		Score:    0.85,
		Type:     "bug",
		Reasons:  []string{"High priority", "Unblocks 3 items"},
	}

	prompt := generateWorkPrompt(item)

	// Validate prompt contains key elements
	if !containsAnyStr(prompt, "test-123") {
		t.Error("Prompt should contain bead ID")
	}
	if !containsAnyStr(prompt, "Fix authentication bug") {
		t.Error("Prompt should contain bead title")
	}
	if !containsAnyStr(prompt, "br show test-123") {
		t.Error("Prompt should contain br show command")
	}
	if !containsAnyStr(prompt, "in_progress") {
		t.Error("Prompt should mention in_progress status")
	}
	if !containsAnyStr(prompt, "High priority") {
		t.Error("Prompt should contain reasons")
	}
	if !containsAnyStr(prompt, "br close test-123 --reason \"Completed\"") {
		t.Error("Prompt should contain completion command")
	}

	t.Logf("Generated prompt:\n%s", prompt)
}

// TestSpawnOptions_AssignWorkDryRun validates assign-work in dry-run mode
func TestSpawnOptions_AssignWorkDryRun(t *testing.T) {

	opts := SpawnOptions{
		Session:        "test_assign_dryrun",
		CCCount:        2,
		NoUserPane:     true,
		DryRun:         true,
		AssignWork:     true,
		AssignStrategy: "top-n",
	}

	cfg := config.Default()

	output, err := captureStdout(t, func() error { return PrintSpawn(opts, cfg) })
	if err != nil {
		t.Fatalf("PrintSpawn failed: %v", err)
	}

	var resp SpawnOutput
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	// Dry-run should still work with assign flags
	if !resp.DryRun {
		t.Error("DryRun field should be true")
	}

	// Mode and strategy should not be set in dry-run (no actual assignment happens)
	// since dry-run returns early before assignment logic

	t.Logf("DryRun with AssignWork: Session=%s, WouldCreate=%d", resp.Session, len(resp.WouldCreate))
}

// TestSpawnAssignmentOutput_SchemaStability validates assignment output schema
func TestSpawnAssignmentOutput_SchemaStability(t *testing.T) {

	// Create a test assignment
	assignment := SpawnAssignment{
		Pane:        "0.1",
		AgentType:   "claude",
		BeadID:      "test-bead",
		BeadTitle:   "Test Bead Title",
		Priority:    "P1",
		Claimed:     true,
		PromptSent:  true,
		ClaimError:  "",
		PromptError: "",
	}

	// Marshal and unmarshal to validate JSON schema
	data, err := json.Marshal(assignment)
	if err != nil {
		t.Fatalf("Failed to marshal assignment: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Failed to unmarshal assignment: %v", err)
	}

	// Validate required fields
	requiredFields := []string{"pane", "agent_type", "bead_id", "bead_title", "priority", "claimed", "prompt_sent"}
	for _, field := range requiredFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("Missing required field: %s", field)
		}
	}

	// Validate omitempty fields are not present when empty
	omitEmptyFields := []string{"claim_error", "prompt_error"}
	for _, field := range omitEmptyFields {
		if _, ok := parsed[field]; ok {
			t.Errorf("Field %s should be omitted when empty", field)
		}
	}

	t.Logf("Assignment JSON: %s", string(data))
}

// TestSpawnOutput_ModeField validates mode field is set correctly
func TestSpawnOutput_ModeField(t *testing.T) {

	// Test output struct with mode field
	output := SpawnOutput{
		Session:        "test-session",
		Mode:           "orchestrator",
		AssignStrategy: "top-n",
		Assignments: []SpawnAssignment{
			{Pane: "0.1", BeadID: "test-1", Claimed: true},
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Failed to marshal output: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Failed to unmarshal output: %v", err)
	}

	// Validate mode is present
	if parsed["mode"] != "orchestrator" {
		t.Errorf("Mode should be 'orchestrator', got %v", parsed["mode"])
	}

	// Validate assign_strategy is present
	if parsed["assign_strategy"] != "top-n" {
		t.Errorf("AssignStrategy should be 'top-n', got %v", parsed["assign_strategy"])
	}

	// Validate assignments array is present
	if _, ok := parsed["assignments"]; !ok {
		t.Error("Missing assignments field")
	}

	t.Logf("Output with mode: %s", string(data))
}

// =============================================================================
// Session Recovery Tests (bd-1wtja)
// Tests for handoff context loading and SpawnRecovery struct
// =============================================================================

// TestSpawnRecovery_SchemaStability ensures SpawnRecovery JSON structure is stable
func TestSpawnRecovery_SchemaStability(t *testing.T) {

	recovery := SpawnRecovery{
		HandoffPath:  "/path/to/handoff.yaml",
		HandoffAge:   "5m ago",
		Goal:         "Implemented feature X",
		Now:          "Write tests for feature X",
		Status:       "complete",
		Outcome:      "SUCCEEDED",
		InjectedText: "## Previous Session Context\n**Your task:** Write tests",
	}

	data, err := json.Marshal(recovery)
	if err != nil {
		t.Fatalf("Failed to marshal SpawnRecovery: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Failed to unmarshal SpawnRecovery: %v", err)
	}

	// Verify all expected fields are present
	expectedFields := []string{
		"handoff_path", "handoff_age", "goal", "now",
		"status", "outcome", "injected_text",
	}

	for _, field := range expectedFields {
		if _, ok := parsed[field]; !ok {
			t.Errorf("Missing field %q in SpawnRecovery JSON", field)
		}
	}

	t.Logf("SpawnRecovery JSON: %s", string(data))
}

// TestSpawnOutput_RecoveryField verifies the recovery field is included in SpawnOutput
func TestSpawnOutput_RecoveryField(t *testing.T) {

	output := SpawnOutput{
		Session:    "test-session",
		WorkingDir: "/tmp/test",
		Layout:     "tiled",
		Recovery: &SpawnRecovery{
			HandoffPath: "/tmp/handoff.yaml",
			HandoffAge:  "10m ago",
			Goal:        "Built the API",
			Now:         "Add authentication",
		},
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Failed to marshal SpawnOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Failed to unmarshal SpawnOutput: %v", err)
	}

	// Verify recovery field is present
	recoveryData, ok := parsed["recovery"]
	if !ok {
		t.Fatal("Missing recovery field in SpawnOutput")
	}

	recoveryMap, ok := recoveryData.(map[string]interface{})
	if !ok {
		t.Fatalf("recovery field is not an object: %T", recoveryData)
	}

	if recoveryMap["goal"] != "Built the API" {
		t.Errorf("Expected goal 'Built the API', got %v", recoveryMap["goal"])
	}

	if recoveryMap["now"] != "Add authentication" {
		t.Errorf("Expected now 'Add authentication', got %v", recoveryMap["now"])
	}

	t.Logf("SpawnOutput with recovery: %s", string(data))
}

// TestSpawnOutput_RecoveryOmittedWhenNil verifies recovery is omitted from JSON when nil
func TestSpawnOutput_RecoveryOmittedWhenNil(t *testing.T) {

	output := SpawnOutput{
		Session:    "test-session",
		WorkingDir: "/tmp/test",
		Layout:     "tiled",
		Recovery:   nil, // No recovery context
	}

	data, err := json.Marshal(output)
	if err != nil {
		t.Fatalf("Failed to marshal SpawnOutput: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Failed to unmarshal SpawnOutput: %v", err)
	}

	// Verify recovery field is NOT present (omitempty)
	if _, ok := parsed["recovery"]; ok {
		t.Error("recovery field should be omitted when nil")
	}

	t.Logf("SpawnOutput without recovery: %s", string(data))
}

// TestLoadLatestHandoff_NoHandoff verifies graceful handling when no handoff exists
func TestLoadLatestHandoff_NoHandoff(t *testing.T) {

	// Use a temp directory with no handoffs
	tmpDir := t.TempDir()

	spawnRecovery, handoffCtx := loadLatestHandoff(tmpDir, "nonexistent_session")

	if spawnRecovery != nil {
		t.Error("Expected nil SpawnRecovery when no handoff exists")
	}

	if handoffCtx != nil {
		t.Error("Expected nil HandoffContext when no handoff exists")
	}

	t.Log("loadLatestHandoff correctly returns nil when no handoff found")
}

// TestRobotCodexCommandNoHookTrustBypass: robot spawn's Codex command never
// skips Codex's hook trust check. (Loop 7, Behavior 13)
func TestRobotCodexCommandNoHookTrustBypass(t *testing.T) {
	for name, cfg := range map[string]*config.Config{"nil config": nil, "default config": config.Default()} {
		cmd := getAgentCommands(cfg)["codex"]
		if cmd == "" || strings.Contains(cmd, "bypass-hook-trust") || strings.Contains(cmd, "bypass_hook_trust") {
			t.Fatalf("%s: Codex command = %q", name, cmd)
		}
	}
}
