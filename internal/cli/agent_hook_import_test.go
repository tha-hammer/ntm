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

// The told_by values ntm's Stop hook and idle nudge stored in told_records
// before Agent Mail kept told records.
const (
	legacyToldByStopHook  = "stop_hook"
	legacyToldByIdleNudge = "idle_nudge"
)

// seedToldRecord writes a told record straight into a state.db's
// told_records table, as ntm wrote it before migration 019. The store must be
// at migration 18 (see openStateDBAt018).
func seedToldRecord(t *testing.T, store *state.Store, project, agent string, messageID int64, toldBy string, toldAt time.Time) {
	t.Helper()
	if _, err := store.DB().Exec(
		`INSERT INTO told_records (project_key, agent_name, message_id, told_by, told_at) VALUES (?, ?, ?, ?, ?)`,
		project, agent, messageID, toldBy, toldAt.UTC().Format(time.RFC3339),
	); err != nil {
		t.Fatalf("insert told record %s #%d: %v", agent, messageID, err)
	}
}

// openStateDBAt018 opens a state.db migrated through 018 only, so it still has
// the told_records table that 019 drops.
func openStateDBAt018(t *testing.T, path string) *state.Store {
	t.Helper()
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	if err := store.MigrateThrough(18); err != nil {
		store.Close()
		t.Fatalf("migrate state.db through 018: %v", err)
	}
	return store
}

// toldRecordsTableExists reports whether the state.db at path still has
// told_records.
func toldRecordsTableExists(t *testing.T, path string) bool {
	t.Helper()
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	defer store.Close()
	var tables int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'told_records'`).Scan(&tables); err != nil {
		t.Fatalf("look for told_records: %v", err)
	}
	return tables > 0
}

// seedMailSnooze saves a mail notice for a message and an agent's snooze of it
// on the notice's attention item, as ntm mail snooze did before Agent Mail
// kept snoozes.
func seedMailSnooze(t *testing.T, store *state.Store, project, agent string, messageID int64, until, now time.Time) {
	t.Helper()
	id := messageID
	cursor, _, err := store.AppendAddressedAttentionEvent(&state.StoredAttentionEvent{
		Ts: now, Category: "mail", EventType: "mail.received", Source: "agent_mail",
		Actionability: "interesting", Severity: "info", Summary: "mail for " + agent,
		RecipientProject: project, RecipientAgent: agent, MessageID: &id,
	})
	if err != nil {
		t.Fatalf("append mail notice %s #%d: %v", agent, messageID, err)
	}
	itemKey, err := store.ResolveAttentionItemKey(cursor)
	if err != nil {
		t.Fatalf("item key for %s #%d: %v", agent, messageID, err)
	}
	item := state.AttentionItemState{ItemKey: itemKey}
	if err := state.SnoozeAttentionItem(&item, until, now); err != nil {
		t.Fatalf("snooze %s #%d: %v", agent, messageID, err)
	}
	if err := store.UpsertAttentionItemState(&item); err != nil {
		t.Fatalf("save snooze %s #%d: %v", agent, messageID, err)
	}
}

// seedImportState gives the helpers' state.db, at migration 18, two told
// records and one active mail snooze, and returns the records Agent Mail
// should get for them, with its told_by names.
func seedImportState(t *testing.T, env *closureEnv) []agentmail.NoticeImportRecord {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	toldAt := now.Add(-time.Hour)
	until := now.Add(2 * time.Hour)
	store := openStateDBAt018(t, env.stateDB())
	seedToldRecord(t, store, "/p", "BlueLake", 7, legacyToldByStopHook, toldAt)
	seedToldRecord(t, store, "/p", "CrimsonFox", 9, legacyToldByIdleNudge, toldAt)
	seedMailSnooze(t, store, "/p", "GhostAgent", 42, until, now)
	store.Close()
	return []agentmail.NoticeImportRecord{
		{ProjectKey: "/p", AgentName: "BlueLake", MessageID: 7, ToldAt: &toldAt, ToldBy: "ntm_stop_hook"},
		{ProjectKey: "/p", AgentName: "CrimsonFox", MessageID: 9, ToldAt: &toldAt, ToldBy: "ntm_idle_nudge"},
		{ProjectKey: "/p", AgentName: "GhostAgent", MessageID: 42, SnoozedUntil: &until},
	}
}

// Loop 8, Behaviors 7 and 16: opening a state.db that still has told records
// imports them (and the active mail snoozes) before migration 019 drops the
// table, with Agent Mail's told_by names. ntm agent-hook import-told, which
// opens the store first, then sends only what is left (the snooze) and
// reports its counts.
func TestAgentHookImportTold(t *testing.T) {
	env := newClosureEnv(t)
	mail := newFakeAgentMail(t)
	env.useAgentMail(mail)
	env.set("AGENT_MAIL_TOKEN", "import-secret")
	want := seedImportState(t, env)

	out := env.run(t, "execute", "agent-hook", "import-told")
	if strings.TrimSpace(out) != "Imported 1, skipped 0, failed 0." {
		t.Fatalf("stdout = %q, want the counts line for the one snooze left", out)
	}
	imports := mail.allImports()
	if len(imports) != 2 || imports[0].Auth != "Bearer import-secret" || imports[1].Auth != "Bearer import-secret" {
		t.Fatalf("imports = %+v, want the open's import and the command's, with the bearer token", imports)
	}
	assertImportRecords(t, imports[0].Records, want)
	assertImportRecords(t, imports[1].Records, want[2:])
	if toldRecordsTableExists(t, env.stateDB()) {
		t.Fatal("told_records still exists after a full import")
	}
}

// Loop 8, Behaviors 7 and 16: when Agent Mail fails a record, opening the
// store keeps told_records (019 waits), and ntm agent-hook import-told sends
// every record again, lists the failure and exits 1, in text and in JSON.
func TestAgentHookImportTold_Failure(t *testing.T) {
	env := newClosureEnv(t)
	mail := newFakeAgentMail(t)
	env.useAgentMail(mail)
	want := seedImportState(t, env)
	mail.failImports(agentmail.NoticeImportFailure{Index: 2, Reason: "unknown_agent"})

	run := env.runHelper("execute", "", "agent-hook", "import-told")
	if run.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout: %s\nstderr: %s", run.code, run.stdout, run.stderr)
	}
	wantOut := "Imported 2, skipped 0, failed 1.\nrecord 2 (GhostAgent #42): unknown_agent\n"
	if run.stdout != wantOut {
		t.Fatalf("stdout = %q, want %q", run.stdout, wantOut)
	}
	imports := mail.allImports()
	if len(imports) != 2 {
		t.Fatalf("imports = %+v, want the open's import and the command's", imports)
	}
	assertImportRecords(t, imports[0].Records, want)
	assertImportRecords(t, imports[1].Records, want)
	if !toldRecordsTableExists(t, env.stateDB()) {
		t.Fatal("told_records was dropped after an import with a failed record")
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
	store := openStateDBAt018(t, env.stateDB())
	seedToldRecord(t, store, "/p", "BlueLake", 7, legacyToldByStopHook, time.Now().UTC())
	store.Close()

	run := env.runHelper("execute", "", "agent-hook", "import-told")
	if run.code != 1 || !strings.Contains(run.stderr, "agent mail server unavailable") {
		t.Fatalf("exit %d, stderr %q; want 1 and the server named unavailable", run.code, run.stderr)
	}
	if !toldRecordsTableExists(t, env.stateDB()) {
		t.Fatal("told_records was dropped with Agent Mail down")
	}
}

// Loop 8, Behavior 7: a told record and a snooze of the same message are sent
// as one record, matching the agent without case; other told_by values pass
// through unchanged.
func TestImportToldRecords_MergesToldAndSnooze(t *testing.T) {
	store := openStateDBAt018(t, filepath.Join(t.TempDir(), "state.db"))
	defer store.Close()
	now := time.Now().UTC().Truncate(time.Second)
	toldAt := now.Add(-time.Hour)
	until := now.Add(time.Hour)
	seedToldRecord(t, store, "/p", "BlueLake", 5, legacyToldByStopHook, toldAt)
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

// Loop 8, Behavior 16: the migration-019 import hook is wired, sends the rows
// as Agent Mail records, and reports success only when every record was saved.
func TestToldImportHook(t *testing.T) {
	if state.ToldImport == nil {
		t.Fatal("state.ToldImport is not set by internal/cli")
	}
	now := time.Now().UTC().Truncate(time.Second)
	until := now.Add(time.Hour)
	rows := state.ToldImportRows{
		Told: []state.ToldRecord{
			{ProjectKey: "/p", AgentName: "BlueLake", MessageID: 7, ToldBy: legacyToldByStopHook, ToldAt: now},
		},
		Snoozes: []state.MailSnooze{{ProjectKey: "/p", AgentName: "bluelake", MessageID: 7, Until: until}},
	}
	want := []agentmail.NoticeImportRecord{
		{ProjectKey: "/p", AgentName: "BlueLake", MessageID: 7, ToldAt: &now, ToldBy: "ntm_stop_hook", SnoozedUntil: &until},
	}

	t.Run("all saved", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		if err := importToldRowsWith(context.Background(), agentmail.NewClient(agentmail.WithBaseURL(mail.url())), rows); err != nil {
			t.Fatalf("import error: %v, want nil", err)
		}
		imports := mail.allImports()
		if len(imports) != 1 {
			t.Fatalf("imports = %+v, want one request", imports)
		}
		assertImportRecords(t, imports[0].Records, want)
	})
	t.Run("a record failed", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		mail.failImports(agentmail.NoticeImportFailure{Index: 0, Reason: "unknown_project"})
		err := importToldRowsWith(context.Background(), agentmail.NewClient(agentmail.WithBaseURL(mail.url())), rows)
		if err == nil || !strings.Contains(err.Error(), "unknown_project") {
			t.Fatalf("import error = %v, want one naming unknown_project", err)
		}
	})
	t.Run("server down", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		url := mail.url()
		mail.server.Close()
		if err := importToldRowsWith(context.Background(), agentmail.NewClient(agentmail.WithBaseURL(url)), rows); err == nil {
			t.Fatal("import error = nil with Agent Mail down")
		}
	})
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
