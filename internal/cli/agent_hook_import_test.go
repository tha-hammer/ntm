package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

// seedToldRecord saves a told record in a state.db.
func seedToldRecord(t *testing.T, store *state.Store, project, agent string, messageID int64, toldBy string, toldAt time.Time) {
	t.Helper()
	won, err := store.ClaimToldRecord(state.ToldRecord{ProjectKey: project, AgentName: agent, MessageID: messageID, ToldBy: toldBy, ToldAt: toldAt})
	if err != nil || !won {
		t.Fatalf("claim told record %s #%d: won %v, %v", agent, messageID, won, err)
	}
}

// seedMailSnooze saves a mail notice for a message and an agent's snooze of it,
// as ntm mail snooze does.
func seedMailSnooze(t *testing.T, store *state.Store, project, agent string, messageID int64, until, now time.Time) {
	t.Helper()
	id := messageID
	if _, _, err := store.AppendAddressedAttentionEvent(&state.StoredAttentionEvent{
		Ts: now, Category: "mail", EventType: "mail.received", Source: "agent_mail",
		Actionability: "interesting", Severity: "info", Summary: "mail for " + agent,
		RecipientProject: project, RecipientAgent: agent, MessageID: &id,
	}); err != nil {
		t.Fatalf("append mail notice %s #%d: %v", agent, messageID, err)
	}
	if _, err := store.SnoozeAddressedMessage(state.SnoozeRequest{ProjectKey: project, AgentName: agent, MessageID: messageID, Until: until, Now: now}); err != nil {
		t.Fatalf("snooze %s #%d: %v", agent, messageID, err)
	}
}

// openEnvStateDB opens the helpers' state.db so a test can seed it.
func openEnvStateDB(t *testing.T, env *closureEnv) *state.Store {
	t.Helper()
	store, err := state.Open(env.stateDB())
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	if err := store.Migrate(); err != nil {
		store.Close()
		t.Fatalf("migrate state.db: %v", err)
	}
	return store
}

// Loop 8, Behavior 7: ntm agent-hook import-told sends the told records and
// the active mail snoozes, with Agent Mail's told_by names, and reports counts.
func TestAgentHookImportTold(t *testing.T) {
	env := newClosureEnv(t)
	mail := newFakeAgentMail(t)
	env.useAgentMail(mail)
	env.set("AGENT_MAIL_TOKEN", "import-secret")

	now := time.Now().UTC().Truncate(time.Second)
	toldAt := now.Add(-time.Hour)
	until := now.Add(2 * time.Hour)
	store := openEnvStateDB(t, env)
	seedToldRecord(t, store, "/p", "BlueLake", 7, state.ToldByStopHook, toldAt)
	seedToldRecord(t, store, "/p", "CrimsonFox", 9, state.ToldByIdleNudge, toldAt)
	seedMailSnooze(t, store, "/p", "GhostAgent", 42, until, now)
	store.Close()

	out := env.run(t, "execute", "agent-hook", "import-told")
	if strings.TrimSpace(out) != "Imported 3, skipped 0, failed 0." {
		t.Fatalf("stdout = %q, want the counts line", out)
	}
	imports := mail.allImports()
	if len(imports) != 1 || imports[0].Auth != "Bearer import-secret" {
		t.Fatalf("imports = %+v, want one request with the bearer token", imports)
	}
	sent := imports[0].Records
	want := []agentmail.NoticeImportRecord{
		{ProjectKey: "/p", AgentName: "BlueLake", MessageID: 7, ToldAt: &toldAt, ToldBy: "ntm_stop_hook"},
		{ProjectKey: "/p", AgentName: "CrimsonFox", MessageID: 9, ToldAt: &toldAt, ToldBy: "ntm_idle_nudge"},
		{ProjectKey: "/p", AgentName: "GhostAgent", MessageID: 42, SnoozedUntil: &until},
	}
	assertImportRecords(t, sent, want)

	mail.failImports(agentmail.NoticeImportFailure{Index: 2, Reason: "unknown_agent"})
	run := env.runHelper("execute", "", "agent-hook", "import-told")
	if run.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout: %s\nstderr: %s", run.code, run.stdout, run.stderr)
	}
	wantOut := "Imported 2, skipped 0, failed 1.\nrecord 2 (GhostAgent #42): unknown_agent\n"
	if run.stdout != wantOut {
		t.Fatalf("stdout = %q, want %q", run.stdout, wantOut)
	}

	jsonRun := env.runHelper("execute", "", "--json", "agent-hook", "import-told")
	if jsonRun.code != 1 {
		t.Fatalf("--json exit code = %d, want 1\nstderr: %s", jsonRun.code, jsonRun.stderr)
	}
	var result agentmail.NoticeImportResult
	if err := json.Unmarshal([]byte(jsonRun.stdout), &result); err != nil {
		t.Fatalf("--json stdout is not the result object: %v\nstdout: %s", err, jsonRun.stdout)
	}
	if result.Imported != 2 || result.Skipped != 0 || len(result.Failed) != 1 || result.Failed[0].Index != 2 || result.Failed[0].Reason != "unknown_agent" {
		t.Fatalf("--json result = %+v", result)
	}
}

// Loop 8, Behavior 7: with Agent Mail down the command fails and says so.
func TestAgentHookImportTold_ServerDown(t *testing.T) {
	env := newClosureEnv(t)
	store := openEnvStateDB(t, env)
	seedToldRecord(t, store, "/p", "BlueLake", 7, state.ToldByStopHook, time.Now().UTC())
	store.Close()

	run := env.runHelper("execute", "", "agent-hook", "import-told")
	if run.code != 1 || !strings.Contains(run.stderr, "agent mail server unavailable") {
		t.Fatalf("exit %d, stderr %q; want 1 and the server named unavailable", run.code, run.stderr)
	}
}

// Loop 8, Behavior 7: a told record and a snooze of the same message are sent
// as one record, matching the agent without case; other told_by values pass
// through unchanged.
func TestImportToldRecords_MergesToldAndSnooze(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	toldAt := now.Add(-time.Hour)
	until := now.Add(time.Hour)
	seedToldRecord(t, store, "/p", "BlueLake", 5, state.ToldByStopHook, toldAt)
	seedMailSnooze(t, store, "/p", "bluelake", 5, until, now)
	seedToldRecord(t, store, "/p", "BlueLake", 6, "operator", toldAt)

	mail := newFakeAgentMail(t)
	client := agentmail.NewClient(agentmail.WithBaseURL(mail.url()), agentmail.WithToken(""))
	result, err := importToldRecords(context.Background(), store, client)
	if err != nil {
		t.Fatalf("importToldRecords: %v", err)
	}
	if result.Imported != 2 {
		t.Fatalf("result = %+v, want 2 imported", result)
	}
	imports := mail.allImports()
	if len(imports) != 1 {
		t.Fatalf("imports = %+v, want one request", imports)
	}
	assertImportRecords(t, imports[0].Records, []agentmail.NoticeImportRecord{
		{ProjectKey: "/p", AgentName: "BlueLake", MessageID: 5, ToldAt: &toldAt, ToldBy: "ntm_stop_hook", SnoozedUntil: &until},
		{ProjectKey: "/p", AgentName: "BlueLake", MessageID: 6, ToldAt: &toldAt, ToldBy: "operator"},
	})
}

// Loop 8, Behavior 7: with nothing to import no request is sent.
func TestImportToldRecords_NothingToImport(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	mail := newFakeAgentMail(t)
	result, err := importToldRecords(context.Background(), store, agentmail.NewClient(agentmail.WithBaseURL(mail.url())))
	if err != nil || result.Imported != 0 || result.Skipped != 0 || len(result.Failed) != 0 {
		t.Fatalf("result = %+v, %v; want zero counts", result, err)
	}
	if imports := mail.allImports(); len(imports) != 0 {
		t.Fatalf("imports = %+v, want none", imports)
	}
}

func assertImportRecords(t *testing.T, got, want []agentmail.NoticeImportRecord) {
	t.Helper()
	format := func(records []agentmail.NoticeImportRecord) string {
		raw, _ := json.Marshal(records)
		return string(raw)
	}
	if format(got) != format(want) {
		t.Fatalf("records sent:\n%s\nwant:\n%s", format(got), format(want))
	}
}
