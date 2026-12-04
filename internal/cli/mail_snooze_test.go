package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"pgregory.net/rapid"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
)

// Loop 9, Behavior 10: README's "Mail reminders" section covers the turn-end
// hook, the idle nudge, the [agent_mail] switches and snoozing, and every key
// and command in it is real.
func TestREADMEMailReminders(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	readme := string(data)
	_, section, ok := strings.Cut(readme, "\n#### Mail reminders\n")
	if !ok {
		t.Fatal("README has no Mail reminders section")
	}
	if coordination := strings.Index(readme, "### 4. Coordination, Reservations, and Human Oversight"); coordination < 0 || coordination > strings.Index(readme, "#### Mail reminders") {
		t.Fatal("the Mail reminders section isn't under Coordination, Reservations, and Human Oversight")
	}
	if end := strings.Index(section, "\n### "); end >= 0 {
		section = section[:end]
	}

	tags := map[string]bool{}
	agentMail := reflect.TypeOf(config.AgentMailConfig{})
	for i := 0; i < agentMail.NumField(); i++ {
		tag, _, _ := strings.Cut(agentMail.Field(i).Tag.Get("toml"), ",")
		tags[tag] = true
	}
	for _, key := range []string{"stop_hook_enabled", "idle_nudge_enabled", "idle_nudge_interval_seconds", "human_typing_quiet_seconds"} {
		if !strings.Contains(section, key) {
			t.Errorf("the section doesn't name the switch %s", key)
		}
	}
	for _, match := range regexp.MustCompile(`(?m)^([a-z_]+) = `).FindAllStringSubmatch(section, -1) {
		if !tags[match[1]] {
			t.Errorf("the section names %s, which isn't an [agent_mail] key", match[1])
		}
	}

	commands := 0
	for _, line := range strings.Split(section, "\n") {
		line = strings.TrimSpace(line)
		var cmd *cobra.Command
		var rest string
		switch {
		case strings.HasPrefix(line, "ntm mail snooze "):
			cmd, rest = newMailSnoozeCmd(), strings.TrimPrefix(line, "ntm mail snooze ")
		case strings.HasPrefix(line, "ntm agent-hook migrate"):
			cmd, rest = newAgentHookMigrateCmd(), strings.TrimPrefix(line, "ntm agent-hook migrate")
		default:
			continue
		}
		commands++
		if err := cmd.ParseFlags(strings.Fields(rest)); err != nil {
			t.Errorf("README command %q: %v", line, err)
		}
	}
	if commands < 2 {
		t.Errorf("the section shows %d snooze or migrate commands, want at least 2", commands)
	}
	if !strings.Contains(section, "(docs/agent-hook-migration.md)") {
		t.Error("the section doesn't link docs/agent-hook-migration.md")
	}
}

// attentionItemStates counts the rows in the helpers' state.db
// attention_item_states table, where ntm once kept mail snoozes. A state.db
// that doesn't exist yet has none.
func (e *closureEnv) attentionItemStates(t *testing.T) int {
	t.Helper()
	if _, err := os.Stat(e.stateDB()); os.IsNotExist(err) {
		return 0
	}
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(e.stateDB()))
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	defer db.Close()
	var tables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'attention_item_states'`).Scan(&tables); err != nil {
		t.Fatalf("look for attention_item_states: %v", err)
	}
	if tables == 0 {
		return 0
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM attention_item_states`).Scan(&rows); err != nil {
		t.Fatalf("count attention_item_states: %v", err)
	}
	return rows
}

// snoozedUntil is the end of agent's snooze on message id in the fake, zero
// when there is none.
func (f *fakeAgentMail) snoozedUntil(agent string, id int) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.notices[agent][id].SnoozedUntil
}

// snoozeAs runs ntm mail snooze in a helper process as agent, which is how an
// agent runs it from its own shell.
func (e *closureEnv) snoozeAs(agent string, args ...string) closureRun {
	e.set("AGENT_NAME", agent)
	return e.runHelper("execute", "", append([]string{"mail", "snooze"}, args...)...)
}

// Loop 8, Behaviors 20, 21 and 22: ntm mail snooze saves the agent's snooze in
// Agent Mail through snooze_message, with --until as RFC3339 UTC, and prints
// the time Agent Mail saved; ntm sets no limit of its own (8 days is
// accepted) and writes no attention item. Agent Mail's refusals (a past time,
// a message not addressed to the agent) are printed with Agent Mail's text,
// exit 1 and change nothing; ntm's own input checks still run first.
func TestClosure_MailSnoozeCommand(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 81, From: "RedStone", Subject: "snooze me"})
	mail.addMessage("RedStone", agentmail.InboxMessage{ID: 82, From: "BlueLake", Subject: "not blue's"})
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.clearIdentityEnv()
	project := env.workDir

	before := time.Now().UTC()
	run := env.snoozeAs("BlueLake", "81", "--until", "30m")
	if run.err != nil {
		t.Fatalf("snooze: code %d, stdout %q, stderr %q", run.code, run.stdout, run.stderr)
	}
	calls := mail.callsFor("snooze_message")
	if len(calls) != 1 || calls[0].Project != project || calls[0].Agent != "BlueLake" || calls[0].MessageID != 81 {
		t.Fatalf("snooze_message calls = %+v, want one for BlueLake's 81 in %s", calls, project)
	}
	sentUntil, err := time.Parse(time.RFC3339, calls[0].Until)
	if err != nil || !strings.HasSuffix(calls[0].Until, "Z") ||
		sentUntil.Before(before.Add(30*time.Minute).Truncate(time.Second)) || sentUntil.After(time.Now().Add(30*time.Minute)) {
		t.Fatalf("until sent = %q (%v), want now+30m as RFC3339 UTC", calls[0].Until, err)
	}
	saved := mail.snoozedUntil("BlueLake", 81)
	if want := fmt.Sprintf("Snoozed message 81 until %s (in 30m).\n", saved.Format(time.RFC3339)); run.stdout != want {
		t.Fatalf("stdout = %q, want %q", run.stdout, want)
	}

	run = env.snoozeAs("BlueLake", "81", "--until", "3h", "--json")
	var out struct {
		Success      bool      `json:"success"`
		MessageID    int64     `json:"message_id"`
		Agent        string    `json:"agent"`
		Project      string    `json:"project"`
		SnoozedUntil time.Time `json:"snoozed_until"`
	}
	if run.err != nil || json.Unmarshal([]byte(run.stdout), &out) != nil || !out.Success || out.MessageID != 81 ||
		out.Agent != "BlueLake" || out.Project != project || !out.SnoozedUntil.Equal(mail.snoozedUntil("BlueLake", 81)) {
		t.Fatalf("json: %+v from %q, %v; want Agent Mail's time %v", out, run.stdout, run.err, mail.snoozedUntil("BlueLake", 81))
	}

	// No local 7-day limit: Agent Mail decides.
	if run := env.snoozeAs("BlueLake", "81", "--until", "8d"); run.err != nil {
		t.Fatalf("--until 8d: code %d, output %q", run.code, run.stdout+run.stderr)
	}
	standing := mail.snoozedUntil("BlueLake", 81)
	if standing.Before(before.Add(8 * 24 * time.Hour).Truncate(time.Second)) {
		t.Fatalf("after --until 8d the snooze ends %v", standing)
	}

	for _, tc := range []struct {
		agent string
		args  []string
		want  string
	}{
		{"BlueLake", []string{"81", "--until", "2020-01-01T00:00:00Z"}, "until must be a future ISO-8601 time"}, // Behavior 21
		{"BlueLake", []string{"82", "--until", "30m"}, "message 82 is not addressed to BlueLake"},               // Behavior 22
		{"SomeoneElse", []string{"81", "--until", "30m"}, "message 81 is not addressed to SomeoneElse"},         // Behavior 22
		{"BlueLake", []string{"81", "--until", "soon"}, "--until must be an RFC3339 time"},
		{"BlueLake", []string{"0", "--until", "30m"}, "message id must be a positive number"},
		{"", []string{"81", "--until", "30m"}, "no Agent Mail name found"},
	} {
		run := env.snoozeAs(tc.agent, tc.args...)
		if run.code != 1 || !strings.Contains(run.stderr, tc.want) {
			t.Errorf("%s %v: code %d, stderr %q; want exit 1 with %q", tc.agent, tc.args, run.code, run.stderr, tc.want)
		}
	}
	if after := mail.snoozedUntil("BlueLake", 81); !after.Equal(standing) {
		t.Fatalf("a refused snooze changed it: %v, was %v", after, standing)
	}
	if other := mail.snoozedUntil("SomeoneElse", 81); !other.IsZero() {
		t.Fatalf("a refused snooze saved one for SomeoneElse: %v", other)
	}
	if rows := env.attentionItemStates(t); rows != 0 {
		t.Fatalf("state.db has %d attention_item_states rows; mail snoozes live in Agent Mail", rows)
	}
}

// Loop 6, Behavior 1: --until takes an RFC3339 time or a duration from now.
func TestParseSnoozeUntil(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.FixedZone("EST", -5*3600))
	cases := []struct {
		raw  string
		want time.Time
	}{
		{"30m", now.Add(30 * time.Minute).UTC()},
		{" 2h ", now.Add(2 * time.Hour).UTC()},
		{"1d", now.Add(24 * time.Hour).UTC()},
		{"45s", now.Add(45 * time.Second).UTC()},
		{"2026-11-09T15:30:00-05:00", time.Date(2026, 11, 9, 20, 30, 0, 0, time.UTC)},
		{"-5m", now.Add(-5 * time.Minute).UTC()}, // parses; the future check rejects it
	}
	for _, tc := range cases {
		got, err := parseSnoozeUntil(tc.raw, now)
		if err != nil || !got.Equal(tc.want) || got.Location() != time.UTC {
			t.Errorf("parseSnoozeUntil(%q) = %v, %v; want %v in UTC", tc.raw, got, err, tc.want)
		}
	}
	for _, raw := range []string{"soon", "", "30x", "tomorrow"} {
		_, err := parseSnoozeUntil(raw, now)
		if !errors.Is(err, errSnoozeUntilForm) {
			t.Errorf("parseSnoozeUntil(%q) error = %v, want errSnoozeUntilForm", raw, err)
		}
	}
	for _, want := range []string{"RFC3339", "2026-11-09T15:30:00Z", "30m", "2h", "1d"} {
		if !contains(errSnoozeUntilForm.Error(), want) {
			t.Errorf("the form error %q doesn't mention %q", errSnoozeUntilForm, want)
		}
	}
}

// Behavior 1 property: a duration, or an RFC3339 time, round-trips to the same
// instant.
func TestParseSnoozeUntil_RoundTripProperty(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		d := time.Duration(rapid.Int64Range(1, 7*24*3600).Draw(rt, "seconds")) * time.Second
		if got, err := parseSnoozeUntil(d.String(), now); err != nil || !got.Equal(now.Add(d)) {
			rt.Fatalf("duration %s: got %v, %v", d, got, err)
		}
		at := now.Add(time.Duration(rapid.Int64Range(-1e6, 1e6).Draw(rt, "offset")) * time.Second)
		if got, err := parseSnoozeUntil(at.Format(time.RFC3339), now); err != nil || !got.Equal(at) {
			rt.Fatalf("time %s: got %v, %v", at, got, err)
		}
	})
}

// waitTypedCount waits until want appears n times in the stand-in's typed
// file, and returns the file.
func waitTypedCount(t *testing.T, agents *screenAgents, pid, want string, n int, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		got := agents.typed(t, pid)
		if strings.Count(got, want) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("stand-in %s: %q typed %d times within %s, want %d (typed %q)", pid, want, strings.Count(got, want), within, n, got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Loop 6, Behavior 12 (Loop 8: the snooze is saved in Agent Mail, and the
// nudge finds the return through fetch_inbox announceable_only): a snooze
// that ends while the agent is idle returns in one reminder, and nothing more
// follows, from the nudge or the hook.
func TestClosure_SnoozeReturnsOnce(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.privateTmux(t)
	agents := env.screenAgentConfig(t, mail, "")
	pid, agent := spawnNudgeAgent(t, env, agents, "returnonce")
	mail.addMessage(agent, agentmail.InboxMessage{ID: 95, From: "RedStone", Subject: "come back"})
	env.startMonitor(t, "returnonce")
	const entry = "[#95] from RedStone: come back"
	waitTypedCount(t, agents, pid, entry, 1, 15*time.Second)
	agents.setScreen(t, pid, "cc_idle.txt")
	first, _ := mail.notice(agent, 95)

	snoozeInSession(t, env, "returnonce", agent, 95, "4s")
	time.Sleep(2 * time.Second)
	if n := strings.Count(agents.typed(t, pid), entry); n != 1 {
		t.Fatalf("reminded %d times while the snooze was active, want 1", n)
	}
	waitTypedCount(t, agents, pid, entry, 2, 12*time.Second)
	agents.setScreen(t, pid, "cc_idle.txt")
	if n, ok := mail.notice(agent, 95); !ok || n.ToldBy != agentmail.ToldByNtmIdleNudge || !n.ToldAt.After(first.ToldAt) {
		t.Fatalf("claim after the return = %+v, first %+v", n, first)
	}
	time.Sleep(3 * time.Second)
	if n := strings.Count(agents.typed(t, pid), entry); n != 2 {
		t.Fatalf("reminded %d times after the return, want 2", n)
	}
	if out := runStopHook(t, env, "returnonce", agent); out != "" {
		t.Fatalf("the hook repeated the returned message: %q", out)
	}
}

// Loop 6, Behavior 13 (Loop 8: snooze in Agent Mail): a snooze that ends
// during a turn is told at the turn end, and the nudge doesn't repeat it once
// the agent is idle.
func TestClosure_SnoozeEndsMidTurn(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.privateTmux(t)
	agents := env.screenAgentConfig(t, mail, "")
	pid, agent := spawnNudgeAgent(t, env, agents, "midturn")
	agents.setScreen(t, pid, "cc_working.txt")
	mail.addMessage(agent, agentmail.InboxMessage{ID: 96, From: "RedStone", Subject: "after your turn"})
	if d := parseStopDecision(t, runStopHook(t, env, "midturn", agent)); !strings.Contains(d.Reason, "[#96]") {
		t.Fatalf("first hook reason = %q", d.Reason)
	}
	snoozeInSession(t, env, "midturn", agent, 96, "2s")
	env.startMonitor(t, "midturn")

	time.Sleep(4 * time.Second)
	if typed := agents.typed(t, pid); strings.Contains(typed, "[#96]") {
		t.Fatalf("typed into a working agent: %q", typed)
	}
	if d := parseStopDecision(t, runStopHook(t, env, "midturn", agent)); !strings.Contains(d.Reason, "[#96] from RedStone: after your turn") {
		t.Fatalf("turn-end reason = %q; want the returned message", d.Reason)
	}
	agents.setScreen(t, pid, "cc_idle.txt")
	time.Sleep(3 * time.Second)
	if typed := agents.typed(t, pid); strings.Contains(typed, "[#96]") {
		t.Fatalf("the nudge repeated what the hook told: %q", typed)
	}
}

// Loop 6, Behavior 14 (Loop 8: the snooze lives in Agent Mail, so the monitor
// keeps none of it): a monitor restart neither types the snoozed message early
// nor loses its return, which comes on time.
func TestClosure_SnoozeSurvivesMonitorRestart(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.privateTmux(t)
	agents := env.screenAgentConfig(t, mail, "")
	pid, agent := spawnNudgeAgent(t, env, agents, "restartsnooze")
	mail.addMessage(agent, agentmail.InboxMessage{ID: 97, From: "RedStone", Subject: "still here"})
	if d := parseStopDecision(t, runStopHook(t, env, "restartsnooze", agent)); !strings.Contains(d.Reason, "[#97]") {
		t.Fatalf("first hook reason = %q", d.Reason)
	}
	snoozeInSession(t, env, "restartsnooze", agent, 97, "6s")
	until := time.Now().Add(6 * time.Second)

	stop := env.startMonitor(t, "restartsnooze")
	time.Sleep(time.Second)
	stop()
	env.startMonitor(t, "restartsnooze")
	time.Sleep(1500 * time.Millisecond)
	if time.Now().Before(until) && strings.Contains(agents.typed(t, pid), "[#97]") {
		t.Fatalf("the new monitor typed the message before its snooze ended: %q", agents.typed(t, pid))
	}
	agents.waitTyped(t, pid, "[#97] from RedStone: still here", 15*time.Second)
}

// snoozeInSession runs ntm mail snooze as the session's agent, for the
// session's project, and fails the test if it fails.
func snoozeInSession(t *testing.T, env *closureEnv, session, agent string, id int, until string) {
	t.Helper()
	run := env.snoozeAs(agent, strconv.Itoa(id), "--until", until, "--project", env.projectDir(session))
	if run.err != nil {
		t.Fatalf("snooze %d: %v\nstdout: %s", id, run.err, run.stdout)
	}
}

// Loop 6, Behavior 6: the Stop hook leaves out an actively snoozed message,
// which was never told before it was snoozed, so only the snooze (saved in
// Agent Mail, Loop 8) hides it.
func TestClosure_HookSkipsSnoozed(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.privateTmux(t)
	agents := env.screenAgentConfig(t, mail, "idle_nudge_enabled = false\n")
	_, agent := spawnNudgeAgent(t, env, agents, "hooksnooze")
	mail.addMessage(agent, agentmail.InboxMessage{ID: 91, From: "RedStone", Subject: "snooze me", Importance: "normal"})
	mail.addMessage(agent, agentmail.InboxMessage{ID: 92, From: "RedStone", Subject: "second", Importance: "high"})
	snoozeInSession(t, env, "hooksnooze", agent, 91, "30m")

	decision := parseStopDecision(t, runStopHook(t, env, "hooksnooze", agent))
	if !strings.Contains(decision.Reason, "[#92] from RedStone: second") || strings.Contains(decision.Reason, "snooze me") {
		t.Fatalf("hook reason = %q; want only the second message", decision.Reason)
	}
	// 92 is told now, so only the snoozed message is left: the hook is silent.
	if out := runStopHook(t, env, "hooksnooze", agent); out != "" {
		t.Fatalf("hook with only snoozed mail printed %q", out)
	}
	if n, ok := mail.notice(agent, 91); ok {
		t.Fatalf("the snoozed message was claimed: %+v", n)
	}
}

// Loop 6, Behavior 7: the nudge leaves out an actively snoozed message, and
// with only snoozed mail types nothing (Loop 8: the snooze is in Agent Mail,
// and fetch_inbox announceable_only leaves it out).
func TestClosure_NudgeSkipsSnoozed(t *testing.T) {
	t.Run("with other mail", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		env := newClosureEnv(t)
		env.privateTmux(t)
		agents := env.screenAgentConfig(t, mail, "")
		pid, agent := spawnNudgeAgent(t, env, agents, "nudgesnooze")
		mail.addMessage(agent, agentmail.InboxMessage{ID: 93, From: "RedStone", Subject: "snooze me"})
		mail.addMessage(agent, agentmail.InboxMessage{ID: 94, From: "RedStone", Subject: "new one"})
		snoozeInSession(t, env, "nudgesnooze", agent, 93, "30m")
		env.startMonitor(t, "nudgesnooze")

		got := agents.waitTyped(t, pid, "new one", 15*time.Second)
		if !strings.Contains(got, "[#94]") || strings.Contains(got, "snooze me") || strings.Contains(got, "[#93]") {
			t.Fatalf("typed = %q; want only message 94", got)
		}
		if n, ok := mail.notice(agent, 93); ok {
			t.Fatalf("the snoozed message was claimed: %+v", n)
		}
	})
	t.Run("only snoozed mail", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		env := newClosureEnv(t)
		env.privateTmux(t)
		agents := env.screenAgentConfig(t, mail, "")
		pid, agent := spawnNudgeAgent(t, env, agents, "onlysnooze")
		mail.addMessage(agent, agentmail.InboxMessage{ID: 95, From: "RedStone", Subject: "snooze me"})
		snoozeInSession(t, env, "onlysnooze", agent, 95, "30m")
		fetchesBefore := len(mail.callsFor("fetch_inbox"))
		env.startMonitor(t, "onlysnooze")
		time.Sleep(3 * time.Second)
		if typed := agents.typed(t, pid); strings.Contains(typed, fakeReminderStart) {
			t.Fatalf("typed a reminder for snoozed mail: %q", typed)
		}
		if n, ok := mail.notice(agent, 95); ok {
			t.Fatalf("the snoozed message was claimed: %+v", n)
		}
		if len(mail.callsFor("fetch_inbox")) == fetchesBefore {
			t.Fatal("the monitor never polled, so this test proves nothing")
		}
	})
}
