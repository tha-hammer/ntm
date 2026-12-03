package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

// Loop 8: ntm no longer drops mail by age itself; Agent Mail's turn-end check
// applies its own age cutoff. The tests below check that what Agent Mail
// announces is told once, whatever the message's age.

// newHookClosure is a closure environment whose helpers reach a fake Agent
// Mail as agent, with a session registry holding the agent's token, so
// "ntm agent-hook stop --project env.workDir" fetches that agent's inbox.
func newHookClosure(t *testing.T, session, agent string) (*closureEnv, *fakeAgentMail) {
	t.Helper()
	mail := newFakeAgentMail(t)
	token := mail.issueToken(agent)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.seedRegistry(t, session, agent, token)
	env.set("AGENT_NAME", agent)
	return env, mail
}

// stopHook runs "ntm agent-hook stop" for the environment's work folder.
func (e *closureEnv) stopHook(t *testing.T) string {
	t.Helper()
	return e.runWithStdin(t, "{}", "execute", "agent-hook", "stop", "--project", e.workDir)
}

// Loop 10, Behavior 5: a message 6 days old with no told record is still told
// at turn end, once. Loop 8: ntm drops nothing by age itself; Agent Mail
// claims it as ntm_stop_hook.
func TestClosure_AgeCutoffYoungMessageTold(t *testing.T) {
	env, mail := newHookClosure(t, "agecut", "BlueLake")
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 901, From: "RedStone", Subject: "still fresh",
		CreatedTS: agentmail.FlexTime{Time: time.Now().UTC().Add(-6 * 24 * time.Hour)}})

	if reason := parseStopDecision(t, env.stopHook(t)).Reason; !strings.Contains(reason, "[#901] from RedStone: still fresh") {
		t.Fatalf("reason = %q, want #901", reason)
	}
	if n, ok := mail.notice("BlueLake", 901); !ok || n.ToldBy != agentmail.ToldByNtmStopHook {
		t.Fatalf("claim on 901 = %+v, %v; want ntm_stop_hook", n, ok)
	}
	if out := env.stopHook(t); out != "" {
		t.Fatalf("second run printed %q, want nothing", out)
	}
}

// Loop 10, Behavior 6 (Sprint 1 failure check): a message dated 1 hour in the
// future is announced, with no warning in the hook log, and the claim an
// earlier run left for another message doesn't change (Loop 8: claims live
// in Agent Mail).
func TestClosure_AgeCutoffFutureTimeTold(t *testing.T) {
	env, mail := newHookClosure(t, "agecut", "BlueLake")
	now := time.Now().UTC()
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 905, From: "RedStone", Subject: "already told",
		CreatedTS: agentmail.FlexTime{Time: now.Add(-2 * time.Hour)}})
	if reason := parseStopDecision(t, env.stopHook(t)).Reason; !strings.Contains(reason, "[#905]") {
		t.Fatalf("earlier run: reason = %q, want #905", reason)
	}
	otherTold, ok := mail.notice("BlueLake", 905)
	if !ok {
		t.Fatalf("earlier run left no claim on 905")
	}

	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 902, From: "RedStone", Subject: "from the future",
		CreatedTS: agentmail.FlexTime{Time: now.Add(time.Hour)}})
	reason := parseStopDecision(t, env.stopHook(t)).Reason
	if !strings.Contains(reason, "[#902] from RedStone: from the future") || strings.Contains(reason, "#905") {
		t.Fatalf("reason = %q, want only #902", reason)
	}
	if n, ok := mail.notice("BlueLake", 902); !ok || n.ToldBy != agentmail.ToldByNtmStopHook {
		t.Fatalf("claim on 902 = %+v, %v; want ntm_stop_hook", n, ok)
	}
	if n, _ := mail.notice("BlueLake", 905); n != otherTold {
		t.Fatalf("claim on 905 = %+v, want unchanged %+v", n, otherTold)
	}
	logData, err := os.ReadFile(filepath.Join(env.dataDir(), "ntm", "logs", agentHookLogName))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read hook log: %v", err)
	}
	if log := string(logData); strings.Contains(log, "level=WARN") || strings.Contains(log, "level=ERROR") {
		t.Fatalf("hook log has a warning: %s", log)
	}
}

// openStore opens and migrates the helpers' state.db, closed when the test
// ends.
func (e *closureEnv) openStore(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.Open(e.stateDB())
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatalf("migrate state.db: %v", err)
	}
	return store
}

// seedNotice stores the mail notice an earlier hook left for agent, expiring
// at expires (notices last 7 days), and returns its cursor.
func (e *closureEnv) seedNotice(t *testing.T, project, agent string, id int64, from, subject string, expires time.Time) int64 {
	t.Helper()
	return seedMailNotice(t, e.openStore(t), project, agent, id, from, subject, expires.Add(-7*24*time.Hour), expires)
}

// Loop 10, Behavior 11 (Sprint 2 failure check): ntm mail snooze refuses a
// time less than SnoozeReturnMargin before the notice expires, and changes
// no snooze state. The latest allowed time is accepted. (Loop 8: told records
// live in Agent Mail, which a refused snooze never calls.)
func TestClosure_SnoozeMarginRefused(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.clearIdentityEnv()
	project := env.workDir
	expires := time.Now().UTC().Add(2 * 24 * time.Hour).Truncate(time.Second)
	cursor := env.seedNotice(t, project, "BlueLake", 920, "RedStone", "snooze me", expires)
	latest := expires.Add(-state.SnoozeReturnMargin)

	run := env.snoozeAs("BlueLake", "920", "--until", latest.Add(time.Minute).Format(time.RFC3339), "--project", project)
	want := "snooze would end after its notice expires: message 920's notice expires at " + expires.Format(time.RFC3339) +
		"; snooze until " + latest.Format(time.RFC3339) + " at the latest"
	if run.err == nil || !strings.Contains(run.stdout+run.stderr, want) {
		t.Fatalf("code %d, output %q; want an error with %q", run.code, run.stdout+run.stderr, want)
	}
	if item, err := env.openStore(t).GetAttentionItemStateByCursor(cursor); err != nil || item != nil {
		t.Fatalf("a refused snooze wrote state: %+v, %v", item, err)
	}
	if calls := mail.allCalls(); len(calls) != 0 {
		t.Fatalf("a refused snooze called Agent Mail: %+v", calls)
	}

	if run := env.snoozeAs("BlueLake", "920", "--until", latest.Format(time.RFC3339), "--project", project); run.err != nil {
		t.Fatalf("at the latest allowed time: code %d, output %q", run.code, run.stdout+run.stderr)
	}
	if active, _ := env.snoozes(t, project, "BlueLake"); len(active) != 1 || active[0].MessageID != 920 || !active[0].Until.Equal(latest) {
		t.Fatalf("active snoozes = %+v, want #920 until %s", active, latest)
	}
	if calls := mail.callsFor("fetch_inbox"); len(calls) != 0 {
		t.Fatalf("fetch_inbox calls = %+v; the notice was there, so Agent Mail shouldn't be asked", calls)
	}
}
