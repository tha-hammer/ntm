package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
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
