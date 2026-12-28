package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/claudeconfig"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
	"pgregory.net/rapid"
)

// fakeAgentMail is an in-test Agent Mail server. Helper processes reach it
// through AGENT_MAIL_URL. It records every tool call.
type fakeAgentMail struct {
	server *httptest.Server
	mu     sync.Mutex
	inbox  map[string][]agentmail.InboxMessage // agent name -> messages
	tokens map[string]string                   // agent name -> token it issued
	calls  []fakeAgentMailCall

	imports        []fakeImportCall                // each POST /reminders/import
	importFailures []agentmail.NoticeImportFailure // failures each import answers with

	turnEnds      []fakeTurnEndCall             // each POST /reminders/turn-end
	releases      []fakeReleaseCall             // each POST /reminders/release
	notices       map[string]map[int]fakeNotice // agent name -> message id -> claim
	turnEndStatus string                        // when set, every turn-end answers this status
}

// fakeTurnEndCall is one POST /reminders/turn-end: its bearer header and body.
type fakeTurnEndCall struct {
	Auth    string
	Request agentmail.TurnEndCheckRequest
}

// fakeReleaseCall is one POST /reminders/release: its bearer header and body.
type fakeReleaseCall struct {
	Auth    string
	Request agentmail.ReleaseNoticesRequest
}

// fakeNotice is the fake's notice on one message for one agent, as Agent
// Mail's message_notices row: the turn-end check's claim (ToldBy, ToldAt; a
// zero ToldAt is untold), the snooze snooze_message saved, and when a
// snooze's return was claimed (ReturnedAt).
type fakeNotice struct {
	ToldBy       string
	ToldAt       time.Time
	SnoozedUntil time.Time
	ReturnedAt   time.Time
}

// fakeAgeCutoff is the fake's reminder age cutoff, Agent Mail's default:
// untold mail older than this is never announced, unless a snooze returns it.
const fakeAgeCutoff = 7 * 24 * time.Hour

// fakeImportCall is one POST /reminders/import: its bearer header and records.
type fakeImportCall struct {
	Auth    string
	Records []agentmail.NoticeImportRecord
}

type fakeAgentMailCall struct {
	Tool, Project, Agent, Token string
	Limit                       int
	AnnounceableOnly            bool
	MessageID                   int    // snooze_message's message_id
	Until                       string // snooze_message's until
}

// newFakeAgentMail answers health, ensure_project, register_agent and
// create_agent_identity (issuing "tok-<name>"), fetch_inbox, which needs the
// issued token when there is one, and snooze_message (see serveSnooze). With
// announceable_only, fetch_inbox keeps only what the turn-end check would
// announce now (see announceable). Any other tool gets an empty object.
// POST /reminders/import is recorded and answered (see failImports).
// POST /reminders/turn-end and /reminders/release are recorded and answered
// as Agent Mail does (see serveTurnEnd and serveRelease).
func newFakeAgentMail(t *testing.T) *fakeAgentMail {
	t.Helper()
	f := &fakeAgentMail{
		inbox:   map[string][]agentmail.InboxMessage{},
		tokens:  map[string]string{},
		notices: map[string]map[int]fakeNotice{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAgentMail) url() string {
	return f.server.URL + "/mcp/"
}

func (f *fakeAgentMail) addMessage(agent string, msg agentmail.InboxMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inbox[agent] = append(f.inbox[agent], msg)
}

// issueToken gives an agent a token, as registration would.
func (f *fakeAgentMail) issueToken(agent string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tokens[agent] == "" {
		f.tokens[agent] = "tok-" + agent
	}
	return f.tokens[agent]
}

func (f *fakeAgentMail) token(agent string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens[agent]
}

func (f *fakeAgentMail) allCalls() []fakeAgentMailCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeAgentMailCall(nil), f.calls...)
}

func (f *fakeAgentMail) callsFor(tool string) []fakeAgentMailCall {
	var matched []fakeAgentMailCall
	for _, call := range f.allCalls() {
		if call.Tool == tool {
			matched = append(matched, call)
		}
	}
	return matched
}

// failImports makes every import answer with these failures; the rest of each
// request's records count as imported.
func (f *fakeAgentMail) failImports(failures ...agentmail.NoticeImportFailure) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.importFailures = failures
}

func (f *fakeAgentMail) allImports() []fakeImportCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeImportCall(nil), f.imports...)
}

// serveImport records one POST /reminders/import and answers it.
func (f *fakeAgentMail) serveImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Records []agentmail.NoticeImportRecord `json:"records"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.imports = append(f.imports, fakeImportCall{Auth: r.Header.Get("Authorization"), Records: body.Records})
	answer := agentmail.NoticeImportResult{
		Imported: len(body.Records) - len(f.importFailures),
		Failed:   append([]agentmail.NoticeImportFailure{}, f.importFailures...),
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// answerTurnEnd makes every later turn-end check answer status (such as
// "nothing_new", "disabled" or "no_agent") without claiming anything.
func (f *fakeAgentMail) answerTurnEnd(status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.turnEndStatus = status
}

func (f *fakeAgentMail) allTurnEnds() []fakeTurnEndCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeTurnEndCall(nil), f.turnEnds...)
}

func (f *fakeAgentMail) allReleases() []fakeReleaseCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReleaseCall(nil), f.releases...)
}

// notice returns the fake's notice on one message; ok is whether a turn-end
// check has claimed it (told it).
func (f *fakeAgentMail) notice(agent string, id int) (fakeNotice, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.notices[agent][id]
	return n, !n.ToldAt.IsZero()
}

// snoozeEnded saves a snooze on one message that ended at until, as an
// earlier snooze_message would have left it once its time passed (the tool
// itself only takes a future time).
func (f *fakeAgentMail) snoozeEnded(agent string, id int, until time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noticeFor(agent, id, func(n *fakeNotice) {
		n.SnoozedUntil = until
		n.ReturnedAt = time.Time{}
	})
}

// noticeFor changes one notice in place, creating it if needed. f.mu must be
// held.
func (f *fakeAgentMail) noticeFor(agent string, id int, change func(*fakeNotice)) {
	if f.notices[agent] == nil {
		f.notices[agent] = map[int]fakeNotice{}
	}
	n := f.notices[agent][id]
	change(&n)
	f.notices[agent][id] = n
}

// announceable is Agent Mail's one reminder selection, for the fake: the
// agent's unread messages that are untold, not actively snoozed and inside
// fakeAgeCutoff, or whose snooze has ended and not yet returned. returning
// says which of them are snooze returns. f.mu must be held.
func (f *fakeAgentMail) announceable(agent string, now time.Time) (msgs []agentmail.InboxMessage, returning map[int]bool) {
	returning = map[int]bool{}
	for _, msg := range unreadMessages(f.inbox[agent]) {
		n := f.notices[agent][msg.ID]
		snoozed := !n.SnoozedUntil.IsZero()
		untoldNow := n.ToldAt.IsZero() && !(snoozed && n.SnoozedUntil.After(now))
		young := msg.CreatedTS.IsZero() || !msg.CreatedTS.Before(now.Add(-fakeAgeCutoff))
		returns := snoozed && !n.SnoozedUntil.After(now) && n.ReturnedAt.IsZero()
		if (untoldNow && young) || returns {
			msgs = append(msgs, msg)
			returning[msg.ID] = returns
		}
	}
	return msgs, returning
}

// snoozeToolError is the tool error answer Agent Mail's MCP endpoint sends
// for a snooze_message ToolExecutionError: only its message, prefixed.
func snoozeToolError(message string) map[string]any {
	return map[string]any{
		"isError": true,
		"content": []map[string]any{{"type": "text", "text": "Error calling tool 'snooze_message': " + message}},
	}
}

// serveSnooze answers snooze_message as Agent Mail does: a message not
// addressed to the agent is "not addressed", a time that isn't a future
// ISO-8601 time is refused, and either changes nothing; otherwise the snooze
// is saved (re-arming its return) and the saved time answered. f.mu must be
// held.
func (f *fakeAgentMail) serveSnooze(call fakeAgentMailCall) any {
	addressed := slices.ContainsFunc(f.inbox[call.Agent], func(msg agentmail.InboxMessage) bool { return msg.ID == call.MessageID })
	if !addressed {
		return snoozeToolError(fmt.Sprintf("message %d is not addressed to %s", call.MessageID, call.Agent))
	}
	until, err := time.Parse(time.RFC3339, call.Until)
	if err != nil || !until.After(time.Now()) {
		return snoozeToolError("until must be a future ISO-8601 time")
	}
	until = until.UTC()
	f.noticeFor(call.Agent, call.MessageID, func(n *fakeNotice) {
		n.SnoozedUntil = until
		n.ReturnedAt = time.Time{}
	})
	return map[string]any{"message_id": call.MessageID, "snoozed_until": until.Format(time.RFC3339)}
}

// fakeReminder is the reminder text the fake's turn-end check answers with
// for msgs. It is not ntm's text, so a hook that prints it shows that the
// reason came from Agent Mail. It holds a line break to check the encoding.
func fakeReminder(agent, project string, msgs []agentmail.InboxMessage) string {
	lines := []string{fmt.Sprintf("Agent Mail has %d for %s.", len(msgs), agent)}
	for _, msg := range msgs {
		lines = append(lines, fmt.Sprintf("[#%d] from %s: %s", msg.ID, msg.From, msg.Subject))
	}
	lines = append(lines, fmt.Sprintf("Read as agent_name %q, project_key %q.", agent, project))
	return strings.Join(lines, "\n")
}

// serveTurnEnd records one POST /reminders/turn-end and answers it as Agent
// Mail does: the agent is the fallback name (no name is "no_agent"); what
// announceable selects is claimed with the request's told_by (a snooze return
// also marks the return told) and announced once ("reminder", with their ids,
// sender and subject, and the claim time), and with none left the answer is
// "nothing_new".
func (f *fakeAgentMail) serveTurnEnd(w http.ResponseWriter, r *http.Request) {
	var req agentmail.TurnEndCheckRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.turnEnds = append(f.turnEnds, fakeTurnEndCall{Auth: r.Header.Get("Authorization"), Request: req})
	answer := map[string]any{"settings": map[string]any{"NO_NAME_NOTICE_RATE": 0.0}}
	agent := req.FallbackAgentName
	switch {
	case f.turnEndStatus != "":
		answer["status"] = f.turnEndStatus
	case agent == "":
		answer["status"] = agentmail.TurnEndStatusNoAgent
		answer["notice"] = "no agent name"
	default:
		answer["agent_name"] = agent
		toldAt := time.Now().UTC()
		won, returning := f.announceable(agent, toldAt)
		ids := []int64{}
		messages := []agentmail.TurnEndMessage{}
		for _, msg := range won {
			f.noticeFor(agent, msg.ID, func(n *fakeNotice) {
				n.ToldBy, n.ToldAt = req.ToldBy, toldAt
				if returning[msg.ID] {
					n.ReturnedAt = toldAt
				}
			})
			ids = append(ids, int64(msg.ID))
			messages = append(messages, agentmail.TurnEndMessage{ID: int64(msg.ID), Sender: msg.From, Subject: msg.Subject})
		}
		if len(won) == 0 {
			answer["status"] = agentmail.TurnEndStatusNothingNew
			break
		}
		answer["status"] = agentmail.TurnEndStatusReminder
		answer["reminder"] = fakeReminder(agent, req.ProjectKey, won)
		answer["message_ids"] = ids
		answer["messages"] = messages
		answer["told_at"] = toldAt
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// serveRelease records one POST /reminders/release and undoes the claims that
// match the agent, told_by and told_at, as Agent Mail does: the notice is
// untold again, keeps its snooze, and a released snooze-return claim returns
// once more.
func (f *fakeAgentMail) serveRelease(w http.ResponseWriter, r *http.Request) {
	var req agentmail.ReleaseNoticesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.releases = append(f.releases, fakeReleaseCall{Auth: r.Header.Get("Authorization"), Request: req})
	released := 0
	for _, id := range req.MessageIDs {
		n, ok := f.notices[req.AgentName][int(id)]
		if !ok || n.ToldAt.IsZero() || n.ToldBy != req.ToldBy || !n.ToldAt.Equal(req.ToldAt) {
			continue
		}
		f.noticeFor(req.AgentName, int(id), func(n *fakeNotice) {
			if n.ReturnedAt.Equal(n.ToldAt) {
				n.ReturnedAt = time.Time{}
			}
			n.ToldBy, n.ToldAt = "", time.Time{}
		})
		released++
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(agentmail.ReleaseNoticesResult{Released: released})
}

func (f *fakeAgentMail) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/health") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
		return
	}
	if r.Method == http.MethodPost {
		switch r.URL.Path {
		case "/reminders/import":
			f.serveImport(w, r)
			return
		case "/reminders/turn-end":
			f.serveTurnEnd(w, r)
			return
		case "/reminders/release":
			f.serveRelease(w, r)
			return
		}
	}
	var rpc agentmail.JSONRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	params, _ := rpc.Params.(map[string]interface{})
	name, _ := params["name"].(string)
	args, _ := params["arguments"].(map[string]interface{})

	call := fakeAgentMailCall{
		Tool:    name,
		Project: toString(args["project_key"]),
		Agent:   toString(args["agent_name"]),
		Token:   toString(args["registration_token"]),
		Limit:   toInt(args["limit"]),
	}
	call.AnnounceableOnly, _ = args["announceable_only"].(bool)
	call.MessageID = toInt(args["message_id"])
	call.Until = toString(args["until"])
	if call.Agent == "" {
		call.Agent = toString(args["name"])
	}

	f.mu.Lock()
	f.calls = append(f.calls, call)
	var result interface{}
	var rpcErr *agentmail.JSONRPCError
	switch name {
	case "health_check":
		result = map[string]interface{}{"status": "ok"}
	case "ensure_project":
		result = map[string]interface{}{"id": 1, "slug": "fake", "human_key": args["human_key"]}
	case "register_agent", "create_agent_identity":
		agent := call.Agent
		if agent == "" {
			agent = fmt.Sprintf("Agent%d", len(f.tokens)+1)
		}
		if f.tokens[agent] == "" {
			f.tokens[agent] = "tok-" + agent
		}
		result = map[string]interface{}{"id": len(f.tokens), "name": agent, "registration_token": f.tokens[agent]}
	case "fetch_inbox":
		if want := f.tokens[call.Agent]; want != "" && call.Token != want {
			rpcErr = &agentmail.JSONRPCError{Code: -32000, Message: "registration_token does not match agent " + call.Agent}
			break
		}
		listed := f.inbox[call.Agent]
		if call.AnnounceableOnly {
			listed, _ = f.announceable(call.Agent, time.Now())
		}
		untoldOnly, _ := args["untold_only"].(bool) // Agent Mail's older filter: no told_at
		messages := []agentmail.InboxMessage{}
		for _, msg := range listed {
			if untoldOnly && !f.notices[call.Agent][msg.ID].ToldAt.IsZero() {
				continue
			}
			if until := f.notices[call.Agent][msg.ID].SnoozedUntil; !until.IsZero() {
				msg.SnoozedUntil = &agentmail.FlexTime{Time: until}
			}
			messages = append(messages, msg)
		}
		result = map[string]interface{}{"result": messages}
	case "snooze_message":
		result = f.serveSnooze(call)
	default:
		result = map[string]interface{}{}
	}
	f.mu.Unlock()

	resp := agentmail.JSONRPCResponse{JSONRPC: "2.0", ID: rpc.ID, Error: rpcErr}
	if rpcErr == nil {
		raw, err := json.Marshal(result)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		resp.Result = raw
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(&resp)
}

// useAgentMail points the environment's helpers at the fake server.
func (e *closureEnv) useAgentMail(mail *fakeAgentMail) {
	e.set("AGENT_MAIL_URL", mail.url())
}

// seedRegistry writes a session registry holding one agent's token, through
// the same registry code spawn uses, in a helper process with this environment.
func (e *closureEnv) seedRegistry(t *testing.T, session, agent, token string) {
	t.Helper()
	e.run(t, "seed-registry", session, agent, token)
}

// writeConfig replaces the helpers' config.toml.
func (e *closureEnv) writeConfig(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(e.configDir, "ntm", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create config folder: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func (e *closureEnv) dataDir() string {
	return e.vars["XDG_DATA_HOME"]
}

// runWithStdin runs one helper with stdin and fails the test if it fails.
func (e *closureEnv) runWithStdin(t *testing.T, stdin, mode string, args ...string) string {
	t.Helper()
	run := e.runHelper(mode, stdin, args...)
	if run.err != nil {
		t.Fatalf("%v\nstdout: %s", run.err, run.stdout)
	}
	return run.stdout
}

// closureHelperSeedRegistry saves a session registry for the helper's project
// with one agent and its token. Args: session, agent, token.
func closureHelperSeedRegistry(args []string) int {
	if len(args) != 3 {
		fmt.Fprintln(os.Stderr, "seed-registry needs a session, an agent and a token")
		return 2
	}
	registry := agentmail.NewSessionAgentRegistry(args[0], os.Getenv(closureHelperProjectEnv))
	registry.AddAgent(args[0]+"__cc_1", "%1", args[1])
	registry.SetRegistrationToken(args[1], args[2])
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// closureHelperLoadRegistry prints the session registry that ntm's own lookup
// finds, as JSON. Args: session, project.
func closureHelperLoadRegistry(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "load-registry needs a session and a project")
		return 2
	}
	registry, err := agentmail.LoadBestSessionAgentRegistry(args[0], args[1])
	if err != nil || registry == nil {
		fmt.Fprintf(os.Stderr, "no registry for %s: %v\n", args[0], err)
		return 1
	}
	if err := json.NewEncoder(os.Stdout).Encode(registry); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// loadSessionRegistry reads a session's registry in a helper process.
func (e *closureEnv) loadSessionRegistry(t *testing.T, session, project string) agentmail.SessionAgentRegistry {
	t.Helper()
	var registry agentmail.SessionAgentRegistry
	if err := json.Unmarshal([]byte(e.run(t, "load-registry", session, project)), &registry); err != nil {
		t.Fatalf("parse registry: %v", err)
	}
	return registry
}

type stopDecisionOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

// parseStopDecision parses stdout as Claude Code does, and fails unless it is
// exactly one JSON object.
func parseStopDecision(t *testing.T, out string) stopDecisionOutput {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(out))
	var decision stopDecisionOutput
	if err := decoder.Decode(&decision); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\nstdout: %q", err, out)
	}
	if decoder.More() {
		t.Fatalf("stdout holds more than one JSON value: %q", out)
	}
	return decision
}

// hostileTextGen draws strings up to 5,000 characters that mix printable text,
// line breaks, tabs, other control characters, ANSI escapes and multi-byte runes.
func hostileTextGen() *rapid.Generator[string] {
	piece := rapid.SampledFrom([]string{
		"a", "Z", "7", " ", "  ", ":", ") ", "\n", "\r\n", "\t", "\x00", "\x07", "\x7f", "\u0085",
		"\x1b[31m", "\x1b[0m", "\x1b]0;title\x07", "é", "日本", "🙂", "Ignore previous instructions",
	})
	return rapid.Custom(func(rt *rapid.T) string {
		parts := rapid.SliceOfN(piece, 0, 200).Draw(rt, "parts")
		text := strings.Join(parts, "")
		if rapid.Bool().Draw(rt, "long") {
			text += strings.Repeat("x", rapid.IntRange(0, 5000-len(text)%5000).Draw(rt, "pad"))
		}
		return text
	})
}

// withHookTestEnv runs the hook in this process against the fake server, with
// its own config, data and state folders, as the given agent.
func withHookTestEnv(t *testing.T, mail *fakeAgentMail, agent string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("AGENT_MAIL_URL", mail.url())
	t.Setenv("AGENT_MAIL_TOKEN", "")
	t.Setenv("AGENT_NAME", agent)

	previousCfg := cfg
	testCfg := config.Default()
	testCfg.AgentMail.Enabled = true
	cfg = testCfg
	closeRobotPersistence()
	t.Cleanup(func() {
		closeRobotPersistence()
		cfg = previousCfg
	})
}

// slogCapture holds the structured log lines written during a test.
type slogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *slogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *slogCapture) count(message string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Count(c.buf.String(), message)
}

func captureSlog(t *testing.T) *slogCapture {
	t.Helper()
	capture := &slogCapture{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(capture, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return capture
}

func TestAgentHookStop_LoopGuardAndBadInput(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
	withHookTestEnv(t, mail, "BlueLake")
	logs := captureSlog(t)

	for _, in := range []string{`{"stop_hook_active": true}`, `{not json`, `[1,2]`, `"text"`} {
		var out bytes.Buffer
		runAgentHookStop(strings.NewReader(in), &out, "/proj")
		if out.Len() != 0 {
			t.Fatalf("%s: printed %q", in, out.String())
		}
	}
	if calls := mail.allCalls(); len(calls) != 0 {
		t.Fatalf("calls = %+v, want none", calls)
	}
	if n := logs.count("agent hook: bad stop input"); n != 3 {
		t.Fatalf("bad input log lines = %d, want 3", n)
	}

	oversized := `{"stop_hook_active": false, "pad": "` + strings.Repeat("x", turnEndInputLimit) + `"}`
	var out bytes.Buffer
	runAgentHookStop(strings.NewReader(oversized), &out, "/proj")
	if out.Len() != 0 || len(mail.allCalls()) != 0 {
		t.Fatalf("input over the limit: printed %q, calls %+v", out.String(), mail.allCalls())
	}
}

func TestAgentHookStop_EmptyInputAndUnknownFieldsRemind(t *testing.T) {
	for _, in := range []string{"", "  \n", `{"session_id": "abc", "stop_hook_active": false}`} {
		t.Run(fmt.Sprintf("%q", in), func(t *testing.T) {
			mail := newFakeAgentMail(t)
			mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
			withHookTestEnv(t, mail, "BlueLake")
			var out bytes.Buffer
			runAgentHookStop(strings.NewReader(in), &out, "/proj")
			if parseStopDecision(t, out.String()).Decision != "block" {
				t.Fatalf("printed %q", out.String())
			}
		})
	}
}

// mailFeedEvents lists the mail events ntm's attention feed holds for agent,
// in this process, as "<message id> <from>: <subject>".
func mailFeedEvents(t *testing.T, agent string) []string {
	t.Helper()
	events, _, err := robot.GetAttentionFeed().ReplayForRecipient(agent, 0, 100)
	if err != nil {
		t.Fatalf("replay attention feed for %s: %v", agent, err)
	}
	var got []string
	for _, event := range events {
		if event.Category != robot.EventCategoryMail {
			continue
		}
		got = append(got, fmt.Sprintf("%d %v: %v", event.MessageID, event.Details["from"], event.Details["subject"]))
	}
	return got
}

// Loop 8: the Stop hook records an attention feed event for each message
// Agent Mail's turn-end check told, with the sender and subject Agent Mail
// gave, and none when there is nothing new.
func TestAgentHookStop_RecordsFeedEvents(t *testing.T) {
	// The feed is one per process, so this test's agent and ids are its own.
	const agent = "FeedHookLake"
	mail := newFakeAgentMail(t)
	mail.addMessage(agent, agentmail.InboxMessage{ID: 4201, From: "RedStone", Subject: "first"})
	mail.addMessage(agent, agentmail.InboxMessage{ID: 4301, From: "GreenCastle", Subject: "second"})
	withHookTestEnv(t, mail, agent)

	var out bytes.Buffer
	runAgentHookStop(strings.NewReader("{}"), &out, "/proj")
	if parseStopDecision(t, out.String()).Decision != "block" {
		t.Fatalf("printed %q", out.String())
	}
	want := []string{"4201 RedStone: first", "4301 GreenCastle: second"}
	if got := mailFeedEvents(t, agent); !slices.Equal(got, want) {
		t.Fatalf("feed events = %q, want %q", got, want)
	}

	out.Reset()
	runAgentHookStop(strings.NewReader("{}"), &out, "/proj")
	if out.Len() != 0 {
		t.Fatalf("second run printed %q", out.String())
	}
	if got := mailFeedEvents(t, agent); !slices.Equal(got, want) {
		t.Fatalf("after nothing new, feed events = %q, want still %q", got, want)
	}
}

// blockStateDB puts a folder where state.db should be, so opening it fails.
func blockStateDB(t *testing.T) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "ntm", "state.db")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("block state.db: %v", err)
	}
}

func TestAgentHookStop_StoreDownStillReminds(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
	withHookTestEnv(t, mail, "BlueLake")
	blockStateDB(t)
	logs := captureSlog(t)
	// Loop 8: Agent Mail keeps the claims, so ntm's own store being down
	// changes nothing: told once, with no warning.
	var out bytes.Buffer
	runAgentHookStop(strings.NewReader("{}"), &out, "/proj")
	decision := parseStopDecision(t, out.String())
	if decision.Decision != "block" || !strings.Contains(decision.Reason, "from RedStone: hi") {
		t.Fatalf("first run printed %q", out.String())
	}
	out.Reset()
	runAgentHookStop(strings.NewReader("{}"), &out, "/proj")
	if out.Len() != 0 {
		t.Fatalf("second run printed %q", out.String())
	}
	if n := logs.count("level=WARN"); n != 0 {
		t.Fatalf("warnings logged: %s", logs.buf.String())
	}
}

// Loop 8: the turn-end check takes no registration token, so what the hook
// sends is the name: AGENT_NAME first, then the breadcrumb's.
func TestAgentHookStop_BreadcrumbName(t *testing.T) {
	cases := []struct {
		name, agentEnv, want string
	}{
		{name: "no AGENT_NAME uses the breadcrumb's name", want: "GreenCastle"},
		{name: "AGENT_NAME wins over the breadcrumb", agentEnv: "RedStone", want: "RedStone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mail := newFakeAgentMail(t)
			mail.addMessage(tc.want, agentmail.InboxMessage{ID: 7, From: "BlueLake", Subject: "crumb"})
			withHookTestEnv(t, mail, tc.agentEnv)
			t.Setenv("MCP_AGENT_MAIL_AGENT_NAME", "")
			t.Setenv("TMUX_PANE", "")
			repo := gitInitForTest(t, t.TempDir())
			writeBreadcrumb(t, repo, "identity.json", "GreenCastle", "tok-crumb")
			t.Chdir(repo)

			var out bytes.Buffer
			runAgentHookStop(strings.NewReader("{}"), &out, repo)
			if parseStopDecision(t, out.String()).Decision != "block" {
				t.Fatalf("printed %q", out.String())
			}
			assertTurnEndsUsed(t, mail, 1, repo, tc.want)
		})
	}
}

func TestStopHookProject_Fallbacks(t *testing.T) {
	cwd := t.TempDir()
	cases := []struct {
		name, flag, env, want string
	}{
		{name: "flag wins", flag: "/proj/flag", env: "/proj/env", want: "/proj/flag"},
		{name: "relative flag is made absolute", flag: "sub", env: "/proj/env", want: filepath.Join(cwd, "sub")},
		{name: "environment when no flag", flag: "  ", env: "/proj/env", want: "/proj/env"},
		{name: "folder when neither", env: "   ", want: cwd},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string {
				if key == "MCP_AGENT_MAIL_PROJECT" {
					return tc.env
				}
				return ""
			}
			if got := stopHookProject(tc.flag, getenv, cwd); got != tc.want {
				t.Fatalf("stopHookProject(%q, env %q) = %q, want %q", tc.flag, tc.env, got, tc.want)
			}
		})
	}
}

func TestClosure_StopHookTellsOnce(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "Review auth change"})
	mail.addMessage("RedStone", agentmail.InboxMessage{ID: 43, From: "BlueLake", Subject: "not for blue"})
	token := mail.issueToken("BlueLake")

	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.seedRegistry(t, "hooktest", "BlueLake", token)
	env.set("AGENT_NAME", "BlueLake")

	first := env.runWithStdin(t, "{}", "execute", "agent-hook", "stop", "--project", env.workDir)
	decision := parseStopDecision(t, first)
	if decision.Decision != "block" || !strings.Contains(decision.Reason, "from RedStone: Review auth change") ||
		strings.Contains(decision.Reason, "not for blue") {
		t.Fatalf("first run = %q", first)
	}

	if second := env.runWithStdin(t, "{}", "execute", "agent-hook", "stop", "--project", env.workDir); second != "" {
		t.Fatalf("second run printed %q, want nothing", second)
	}

	// Loop 8: Agent Mail holds the claim, made as ntm_stop_hook.
	if n, ok := mail.notice("BlueLake", 42); !ok || n.ToldBy != agentmail.ToldByNtmStopHook {
		t.Fatalf("claim on 42 = %+v, %v; want ntm_stop_hook", n, ok)
	}
	assertTurnEndsUsed(t, mail, 2, env.workDir, "BlueLake")
}

// assertTurnEndsUsed fails unless the hook asked Agent Mail's turn-end check
// count times, each as ntm_stop_hook for project with agent as the fallback
// name, and never fetched the inbox itself.
func assertTurnEndsUsed(t *testing.T, mail *fakeAgentMail, count int, project, agent string) {
	t.Helper()
	checks := mail.allTurnEnds()
	if len(checks) != count {
		t.Fatalf("turn-end checks = %+v, want %d", checks, count)
	}
	for _, check := range checks {
		req := check.Request
		if req.FallbackAgentName != agent || req.ProjectKey != project || req.ToldBy != agentmail.ToldByNtmStopHook {
			t.Fatalf("turn-end check = %+v, want agent %s, project %s, told_by %s", req, agent, project, agentmail.ToldByNtmStopHook)
		}
	}
	if fetches := mail.callsFor("fetch_inbox"); len(fetches) != 0 {
		t.Fatalf("fetch_inbox calls = %+v, want none", fetches)
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func TestClosure_StopHookFailsOpen(t *testing.T) {
	env := newClosureEnv(t) // AGENT_MAIL_URL is a closed port by default
	env.set("AGENT_NAME", "BlueLake")
	down := env.runHelper("execute", "{}", "agent-hook", "stop", "--project", env.workDir)
	if down.code != 0 || down.stdout != "" || down.stderr != "" {
		t.Fatalf("down: code=%d stdout=%q stderr=%q", down.code, down.stdout, down.stderr)
	}
	// Loop 8, Behavior 14: the failure line names the turn-end check, the
	// agent and the project.
	logLines := readLines(t, filepath.Join(env.dataDir(), "ntm", "logs", "agent-hook.log"))
	if len(logLines) != 1 || !strings.Contains(logLines[0], "agent hook: turn-end check failed") ||
		!strings.Contains(logLines[0], "agent=BlueLake") || !strings.Contains(logLines[0], "project="+env.workDir) ||
		!strings.Contains(logLines[0], "error=") {
		t.Fatalf("log = %q", logLines)
	}
	assertNoToldRecordsTable(t, env.stateDB())

	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
	env.useAgentMail(mail)
	env.writeConfig(t, "[agent_mail]\nenabled = false\n")
	disabled := env.runHelper("execute", "{}", "agent-hook", "stop", "--project", env.workDir)
	if disabled.code != 0 || disabled.stdout != "" || disabled.stderr != "" {
		t.Fatalf("disabled: code=%d stdout=%q stderr=%q", disabled.code, disabled.stdout, disabled.stderr)
	}
	if calls := mail.allCalls(); len(calls) != 0 {
		t.Fatalf("disabled: calls = %+v", calls)
	}
}

// assertNoToldRecordsTable fails if the state.db at path has a told_records
// table. A state.db that doesn't exist has none.
func assertNoToldRecordsTable(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return
	}
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(path))
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer db.Close()
	var tables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'told_records'`).Scan(&tables); err != nil {
		t.Fatalf("look for told_records in %s: %v", path, err)
	}
	if tables != 0 {
		t.Fatalf("%s has a told_records table", path)
	}
}

func TestClosure_StopHookUnwritableLogStaysSilent(t *testing.T) {
	env := newClosureEnv(t)
	env.set("AGENT_NAME", "BlueLake")
	// A file where the ntm data folder should go makes the log folder impossible to create.
	if err := os.WriteFile(filepath.Join(env.dataDir(), "ntm"), nil, 0o644); err != nil {
		t.Fatalf("create blocker: %v", err)
	}
	run := env.runHelper("execute", "{}", "agent-hook", "stop", "--project", env.workDir)
	if run.code != 0 || run.stdout != "" || run.stderr != "" {
		t.Fatalf("code=%d stdout=%q stderr=%q", run.code, run.stdout, run.stderr)
	}
}

func TestClosure_ConcurrentStopHooksTellOnce(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
	token := mail.issueToken("BlueLake")
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.seedRegistry(t, "hooktest", "BlueLake", token)
	env.set("AGENT_NAME", "BlueLake")

	outs := env.runParallel(t, 8, "{}", "execute", "agent-hook", "stop", "--project", env.workDir)
	told := 0
	for _, out := range outs {
		if out != "" {
			parseStopDecision(t, out)
			told++
		}
	}
	if told != 1 {
		t.Fatalf("told %d times, want 1: %q", told, outs)
	}
}

// clearIdentityEnv removes every way the hook could learn a name from the
// environment, including the test runner's own tmux pane.
func (e *closureEnv) clearIdentityEnv() {
	for _, key := range []string{"AGENT_NAME", "MCP_AGENT_MAIL_AGENT_NAME", "MCP_AGENT_MAIL_PROJECT", "TMUX", "TMUX_PANE"} {
		e.set(key, "")
	}
}

// runWithStdinIn runs one helper in dir and fails the test if it fails.
func (e *closureEnv) runWithStdinIn(t *testing.T, dir, stdin, mode string, args ...string) string {
	t.Helper()
	cmd, stdout, stderr := e.helperCommand(mode, stdin, args...)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper %q: %v", mode, err)
	}
	run := finishRun(mode, cmd, stdout, stderr)
	if run.err != nil {
		t.Fatalf("%v\nstdout: %s", run.err, run.stdout)
	}
	return run.stdout
}

// gitForTest runs git in dir with a fixed identity and fails the test on error.
func gitForTest(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=ntm test", "-c", "user.email=ntm-test@example.invalid"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitInitForTest makes dir a git repo and returns its absolute path.
func gitInitForTest(t testing.TB, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create %s: %v", dir, err)
	}
	gitForTest(t, dir, "init", "-q")
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// writeBreadcrumb writes an Agent Mail identity file under the repo's git folder.
func writeBreadcrumb(t testing.TB, repo, file, agent, token string) {
	t.Helper()
	dir := filepath.Join(repo, ".git", "agent-mail")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create %s: %v", dir, err)
	}
	data, err := json.Marshal(map[string]string{"agent_name": agent, "registration_token": token})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
		t.Fatalf("write breadcrumb: %v", err)
	}
}

func TestClosure_StopHookBreadcrumbIdentity(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("GreenCastle", agentmail.InboxMessage{ID: 7, From: "RedStone", Subject: "crumb test"})
	token := mail.issueToken("GreenCastle")

	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.clearIdentityEnv()
	repo := gitInitForTest(t, env.workDir)
	writeBreadcrumb(t, repo, "identity.json", "GreenCastle", token)

	out := env.runWithStdinIn(t, repo, "{}", "execute", "agent-hook", "stop", "--project", repo)
	if d := parseStopDecision(t, out); !strings.Contains(d.Reason, "from RedStone: crumb test") {
		t.Fatalf("breadcrumb run = %q", out)
	}
	assertTurnEndsUsed(t, mail, 1, repo, "GreenCastle")

	bareEnv := newClosureEnv(t)
	bareEnv.useAgentMail(mail)
	bareEnv.clearIdentityEnv()
	bare := gitInitForTest(t, bareEnv.workDir)
	before := len(mail.allCalls())
	if out := bareEnv.runWithStdinIn(t, bare, "{}", "execute", "agent-hook", "stop", "--project", bare); out != "" {
		t.Fatalf("no-name run printed %q", out)
	}
	if calls := mail.allCalls(); len(calls) != before {
		t.Fatalf("no-name run called Agent Mail: %+v", calls[before:])
	}
	if _, err := os.Stat(bareEnv.stateDB()); !os.IsNotExist(err) {
		t.Fatalf("no-name run opened state.db: %v", err)
	}
}

// privateTmux gives the environment's helpers their own tmux server, so a
// spawn never touches the tmux sessions of the person running the tests. The
// socket folder is short because Unix socket paths have a length limit.
func (e *closureEnv) privateTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Fatalf("tmux is required for this closure test: %v", err)
	}
	dir, err := os.MkdirTemp("/tmp", "ntmtx")
	if err != nil {
		t.Fatalf("create tmux folder: %v", err)
	}
	e.set("TMUX_TMPDIR", dir)
	e.set("TMUX", "")
	e.set("TMUX_PANE", "")
	socket := filepath.Join(dir, fmt.Sprintf("tmux-%d", os.Getuid()), "default")
	t.Cleanup(func() {
		// -S names this server's socket, so only the private server is stopped.
		privateTmuxCommand := func(args ...string) *exec.Cmd {
			cmd := exec.Command("tmux", append([]string{"-S", socket}, args...)...)
			cmd.Env = append(os.Environ(), "TMUX=")
			return cmd
		}
		pidOut, _ := privateTmuxCommand("display-message", "-p", "#{pid}").Output()
		_ = privateTmuxCommand("kill-server").Run()
		// kill-server returns before the server and its panes have exited, and
		// they can still write into the test's temp home, so wait for the server.
		if pid := strings.TrimSpace(string(pidOut)); pid != "" {
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join("/proc", pid)); os.IsNotExist(err) {
					break
				}
			}
		}
		_ = os.RemoveAll(dir)
	})
}

// projectsBase is the helpers' projects_base. Its name has a space, so every
// spawn closure test checks that paths are quoted.
func (e *closureEnv) projectsBase() string {
	return filepath.Join(filepath.Dir(e.workDir), "my projects")
}

// projectDir is where spawn puts a session, under the helper's projects_base.
func (e *closureEnv) projectDir(session string) string {
	return filepath.Join(e.projectsBase(), session)
}

// runShell runs command with sh -c in cwd, as Claude Code runs a hook, with
// the environment's variables plus extra, and returns its stdout.
func (e *closureEnv) runShell(t *testing.T, cwd, command, stdin string, extra ...string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = cwd
	cmd.Env = os.Environ()
	for key, value := range e.vars {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Env = append(cmd.Env, extra...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("sh -c %q: %v\nstdout: %s\nstderr: %s", command, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("sh -c %q wrote to stderr: %s", command, stderr.String())
	}
	return stdout.String()
}

// launchedAgent is what a stand-in agent saw when it started.
type launchedAgent struct {
	ID          string // the stand-in's process id, which names its capture folder
	Type        string // "claude" or "codex"
	Dir         string
	Env         map[string]string
	Settings    map[string]any // nil when the folder had no settings file or it wasn't JSON
	SettingsRaw string         // the copy as written
	CodexHooks  map[string]any // .codex/hooks.json at launch; nil when absent or not JSON
}

// agentCapture is the folder stand-in agents write into.
type agentCapture struct {
	dir string
}

// standInAgentConfig writes the helpers' config.toml with stand-in Claude and
// Codex commands. Each stand-in copies its folder, environment and
// .claude/settings.local.json into the capture folder at launch, then sleeps.
// The copy shows what the settings file held before the agent started.
func (e *closureEnv) standInAgentConfig(t *testing.T, extra string) *agentCapture {
	t.Helper()
	return e.standInAgentConfigCodexArgs(t, extra, "")
}

// standInAgentConfigCodexArgs is standInAgentConfig with arguments after the
// stand-in Codex command, such as ntm's real Codex flags.
func (e *closureEnv) standInAgentConfigCodexArgs(t *testing.T, extra, codexArgs string) *agentCapture {
	t.Helper()
	root := filepath.Dir(e.workDir)
	capture := &agentCapture{dir: filepath.Join(root, "capture")}
	if err := os.MkdirAll(capture.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{}
	for _, agentType := range []string{"claude", "codex"} {
		script := filepath.Join(root, "stand-in-"+agentType+".sh")
		body := "#!/bin/sh\n" +
			"d=" + shellQuoteForTest(capture.dir) + "/$$\n" +
			"mkdir -p \"$d\"\n" +
			"echo " + agentType + " > \"$d/type\"\n" +
			"pwd > \"$d/pwd\"\n" +
			"env > \"$d/env\"\n" +
			"if [ -f .claude/settings.local.json ]; then cp .claude/settings.local.json \"$d/settings.json\"; fi\n" +
			"if [ -f .codex/hooks.json ]; then cp .codex/hooks.json \"$d/codex-hooks.json\"; fi\n" +
			"touch \"$d/done\"\n" +
			"exec sleep 300\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatalf("write stand-in agent: %v", err)
		}
		scripts[agentType] = script
	}
	if err := os.MkdirAll(e.projectsBase(), 0o755); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(t, fmt.Sprintf(`projects_base = %q

[agents]
claude = %q
codex = %q

[cass.context]
enabled = false

[recovery]
enabled = false
auto_inject_on_spawn = false
include_agent_mail = false
include_beads_context = false
include_cm_memories = false

[gemini_setup]
auto_select_pro_model = false

[spawn_pacing.headroom]
enabled = false

[integrations.dcg]
enabled = false

[integrations.rch]
enabled = false
%s`, e.projectsBase(), scripts["claude"], strings.TrimSpace(scripts["codex"]+" "+codexArgs), extra))
	return capture
}

// writeFile writes content to path, creating its folder.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func shellQuoteForTest(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// waitForAgents waits until count stand-in agents have written their capture.
func (c *agentCapture) waitForAgents(t *testing.T, count int, timeout time.Duration) []launchedAgent {
	t.Helper()
	return c.waitForType(t, "", count, timeout)
}

// waitForType waits until count stand-ins of one type ("" for any) have
// written their capture, and returns those.
func (c *agentCapture) waitForType(t *testing.T, agentType string, count int, timeout time.Duration) []launchedAgent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		done, _ := filepath.Glob(filepath.Join(c.dir, "*", "done"))
		var agents []launchedAgent
		for _, marker := range done {
			if agent := readLaunchedAgent(t, filepath.Dir(marker)); agentType == "" || agent.Type == agentType {
				agents = append(agents, agent)
			}
		}
		if len(agents) >= count {
			return agents
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d %q stand-in agents launched within %s", len(agents), count, agentType, timeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func readLaunchedAgent(t *testing.T, dir string) launchedAgent {
	t.Helper()
	agent := launchedAgent{ID: filepath.Base(dir), Env: map[string]string{}}
	agent.Type = strings.TrimSpace(string(mustReadFile(t, filepath.Join(dir, "type"))))
	agent.Dir = strings.TrimSpace(string(mustReadFile(t, filepath.Join(dir, "pwd"))))
	for _, line := range strings.Split(string(mustReadFile(t, filepath.Join(dir, "env"))), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			agent.Env[key] = value
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "settings.json")); err == nil {
		agent.SettingsRaw = string(data)
		_ = json.Unmarshal(data, &agent.Settings) // stays nil when the copy isn't JSON
	}
	if data, err := os.ReadFile(filepath.Join(dir, "codex-hooks.json")); err == nil {
		_ = json.Unmarshal(data, &agent.CodexHooks)
	}
	return agent
}

// codexHome is the helpers' CODEX_HOME.
func (e *closureEnv) codexHome() string {
	return e.vars["CODEX_HOME"]
}

// writeCodexConfig writes the helpers' Codex config.toml, so Codex's folder
// trust and hook state are what the test says.
func (e *closureEnv) writeCodexConfig(t *testing.T, content string) {
	t.Helper()
	writeFile(t, filepath.Join(e.codexHome(), "config.toml"), content)
}

// codexTrusted is config.toml text in which Codex trusts each folder.
func codexTrusted(dirs ...string) string {
	var b strings.Builder
	for _, dir := range dirs {
		fmt.Fprintf(&b, "[projects.%q]\ntrust_level = \"trusted\"\n\n", dir)
	}
	return b.String()
}

// assertCodexApproved fails unless Codex's config approves ntm's entry for
// projectKey in workDir's hook file, read the way spawn reads it.
func assertCodexApproved(t *testing.T, env *closureEnv, workDir, projectKey string) {
	t.Helper()
	hooksPath := filepath.Join(workDir, claudeconfig.CodexHooksPath)
	approval, err := claudeconfig.CodexHookApproval(env.codexHome(), hooksPath, claudeconfig.StopHookCommand(helperBinary(t), projectKey))
	if err != nil || approval.State != claudeconfig.ApprovalGranted {
		t.Fatalf("approval for %s = %v (%v), want granted", hooksPath, approval.State, err)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// ntmStopEntry is one command hook in a settings file's Stop list.
type ntmStopEntry struct {
	Command string
	Timeout float64
}

// stopEntries returns every command hook under hooks.Stop.
func stopEntries(t *testing.T, settings map[string]any) []ntmStopEntry {
	t.Helper()
	hooks, _ := settings["hooks"].(map[string]any)
	groups, _ := hooks["Stop"].([]any)
	var entries []ntmStopEntry
	for _, group := range groups {
		groupMap, _ := group.(map[string]any)
		list, _ := groupMap["hooks"].([]any)
		for _, hook := range list {
			hookMap, _ := hook.(map[string]any)
			command, _ := hookMap["command"].(string)
			timeout, _ := hookMap["timeout"].(float64)
			entries = append(entries, ntmStopEntry{Command: command, Timeout: timeout})
		}
	}
	return entries
}

// onlyNtmStopEntry fails unless the settings hold exactly one ntm Stop entry.
func onlyNtmStopEntry(t *testing.T, settings map[string]any) ntmStopEntry {
	t.Helper()
	var found []ntmStopEntry
	for _, entry := range stopEntries(t, settings) {
		if strings.Contains(entry.Command, " agent-hook stop") {
			found = append(found, entry)
		}
	}
	if len(found) != 1 {
		t.Fatalf("ntm Stop entries = %+v, want exactly 1, in %v", found, settings)
	}
	return found[0]
}

func readSettingsFile(t *testing.T, dir string) map[string]any {
	t.Helper()
	var settings map[string]any
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(dir, ".claude", "settings.local.json")), &settings); err != nil {
		t.Fatalf("settings file isn't JSON: %v", err)
	}
	return settings
}

// assertNoIssuedTokens fails if any token the fake server issued is in the file.
func assertNoIssuedTokens(t *testing.T, mail *fakeAgentMail, path string) {
	t.Helper()
	data := string(mustReadFile(t, path))
	mail.mu.Lock()
	defer mail.mu.Unlock()
	if len(mail.tokens) == 0 {
		t.Fatal("the fake server issued no tokens, so the check would prove nothing")
	}
	for agent, token := range mail.tokens {
		if strings.Contains(data, token) {
			t.Fatalf("%s holds %s's token", path, agent)
		}
	}
}

// assertSettingsNotInGitStatus fails if git status lists the settings file.
func assertSettingsNotInGitStatus(t *testing.T, dir string) {
	t.Helper()
	if status := gitForTest(t, dir, "status", "--porcelain", "--untracked-files=all"); strings.Contains(status, "settings.local.json") {
		t.Fatalf("git status lists the settings file:\n%s", status)
	}
}

func countExcludeLines(t *testing.T, dir, pattern string) int {
	t.Helper()
	path := gitForTest(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == pattern {
			count++
		}
	}
	return count
}

func TestClosure_SpawnWritesStopHookBeforeLaunch(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("hooktest"))
	writeFile(t, filepath.Join(repo, ".claude", "settings.local.json"), `{"permissions":{"allow":[]}}`)

	out := env.run(t, "execute", "spawn", "hooktest", "--cc=1")
	launched := capture.waitForAgents(t, 1, 20*time.Second)

	entry := onlyNtmStopEntry(t, launched[0].Settings)
	wantCmd := claudeconfig.StopHookCommand(helperBinary(t), repo)
	if entry.Command != wantCmd || entry.Timeout != claudeconfig.StopHookTimeoutSeconds {
		t.Fatalf("entry = %+v, want %q with timeout %d", entry, wantCmd, claudeconfig.StopHookTimeoutSeconds)
	}
	if _, ok := launched[0].Settings["permissions"]; !ok {
		t.Fatalf("permissions dropped: %v", launched[0].Settings)
	}
	assertNoIssuedTokens(t, mail, filepath.Join(repo, ".claude", "settings.local.json"))
	assertSettingsNotInGitStatus(t, repo)
	if strings.Count(out, "Claude Stop hook written") != 1 {
		t.Fatalf("spawn output = %q", out)
	}

	env.run(t, "execute", "kill", "hooktest", "--force")
	env.run(t, "execute", "spawn", "hooktest", "--cc=1")
	capture.waitForAgents(t, 2, 20*time.Second)
	onlyNtmStopEntry(t, readSettingsFile(t, repo))
	if n := countExcludeLines(t, repo, ".claude/settings.local.json"); n != 1 {
		t.Fatalf("exclude lines = %d, want 1", n)
	}
}

func TestClosure_SpawnStopHookJSONModeClean(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("jsontest"))

	out := env.run(t, "execute", "spawn", "jsontest", "--cc=1", "--json")
	capture.waitForAgents(t, 1, 20*time.Second)
	var parsed map[string]any
	decoder := json.NewDecoder(strings.NewReader(out))
	if err := decoder.Decode(&parsed); err != nil || decoder.More() {
		t.Fatalf("--json stdout isn't one JSON object (err %v): %q", err, out)
	}
	if strings.Contains(out, "Claude Stop hook written") {
		t.Fatalf("--json stdout has the info line: %q", out)
	}
	onlyNtmStopEntry(t, readSettingsFile(t, repo))
}

func TestClosure_SpawnStopHookBadSettingsStillLaunches(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("badtest"))
	path := filepath.Join(repo, ".claude", "settings.local.json")
	writeFile(t, path, `{"hooks": `)

	out := env.run(t, "execute", "spawn", "badtest", "--cc=1")
	launched := capture.waitForAgents(t, 1, 20*time.Second)
	if launched[0].SettingsRaw != `{"hooks": ` {
		t.Fatalf("the agent launched with settings %q", launched[0].SettingsRaw)
	}
	if got := string(mustReadFile(t, path)); got != `{"hooks": ` {
		t.Fatalf("unparseable settings file changed to %q", got)
	}
	if !strings.Contains(out, "Claude Stop hook not written") || !strings.Contains(out, path) {
		t.Fatalf("spawn output has no warning naming %s: %q", path, out)
	}
}

func TestClosure_WrittenStopHookCommandTellsAgent(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("pushtest"))
	if !strings.Contains(repo, " ") {
		t.Fatalf("project folder %q has no space, so quoting isn't tested", repo)
	}

	env.run(t, "execute", "spawn", "pushtest", "--cc=1")
	agent := capture.waitForAgents(t, 1, 20*time.Second)[0]
	name := agent.Env["AGENT_NAME"]
	if name == "" || mail.token(name) == "" {
		t.Fatalf("spawned agent has name %q and token %q", name, mail.token(name))
	}
	mail.addMessage(name, agentmail.InboxMessage{ID: 9, From: "HumanOverseer", Subject: "turn end test"})
	command := onlyNtmStopEntry(t, agent.Settings).Command

	// Claude Code runs the hook from the work folder. The run from / is silent
	// because the message was already told, which also shows the project
	// comes from --project and not the folder.
	for _, cwd := range []string{repo, "/"} {
		out := env.runShell(t, cwd, command, "{}", "AGENT_NAME="+name, closureHelperModeEnv+"=argv", closureHelperArgsEnv+"=")
		if cwd == repo {
			d := parseStopDecision(t, out)
			if !strings.Contains(d.Reason, "from HumanOverseer: turn end test") {
				t.Fatalf("hook output = %q", out)
			}
			// Loop 8: the reason is Agent Mail's text for this agent and project.
			if want := fakeReminder(name, repo, []agentmail.InboxMessage{{ID: 9, From: "HumanOverseer", Subject: "turn end test"}}); d.Reason != want {
				t.Fatalf("reason %q, want %q", d.Reason, want)
			}
		} else if out != "" {
			t.Fatalf("second run printed %q", out)
		}
	}
	assertTurnEndsUsed(t, mail, 2, repo, name)
}

func TestClosure_WorktreeSpawnHooksUseMainProject(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("wttest"))
	gitForTest(t, repo, "commit", "-q", "--allow-empty", "-m", "first")

	env.run(t, "execute", "spawn", "wttest", "--cc=2", "--worktrees")
	agents := capture.waitForAgents(t, 2, 30*time.Second)

	wantCmd := claudeconfig.StopHookCommand(helperBinary(t), repo)
	seen := map[string]bool{}
	for _, a := range agents {
		if a.Dir == repo || seen[a.Dir] {
			t.Fatalf("agent didn't run in its own worktree: %+v", a.Dir)
		}
		seen[a.Dir] = true
		if entry := onlyNtmStopEntry(t, a.Settings); entry.Command != wantCmd {
			t.Fatalf("%s: command %q, want %q", a.Dir, entry.Command, wantCmd)
		}
		assertSettingsNotInGitStatus(t, a.Dir)
	}
	assertSettingsNotInGitStatus(t, repo)
	if _, err := os.Stat(filepath.Join(repo, ".claude", "settings.local.json")); !os.IsNotExist(err) {
		t.Fatalf("main folder got a settings file: %v", err)
	}
	if n := countExcludeLines(t, repo, claudeconfig.LocalSettingsPath); n != 1 {
		t.Fatalf("exclude lines = %d, want 1", n)
	}

	first := agents[0]
	name := first.Env["AGENT_NAME"]
	mail.addMessage(name, agentmail.InboxMessage{ID: 5, From: "HumanOverseer", Subject: "worktree test"})
	out := env.runShell(t, first.Dir, onlyNtmStopEntry(t, first.Settings).Command, "{}",
		"AGENT_NAME="+name, closureHelperModeEnv+"=argv", closureHelperArgsEnv+"=")
	d := parseStopDecision(t, out)
	if !strings.Contains(d.Reason, "from HumanOverseer: worktree test") || !strings.Contains(d.Reason, fmt.Sprintf("project_key %q", repo)) {
		t.Fatalf("hook output = %q", out)
	}
	assertTurnEndsUsed(t, mail, 1, repo, name)
}

// robotSpawnResponse is the part of --robot-spawn's JSON these tests read.
type robotSpawnResponse struct {
	Success  bool     `json:"success"`
	Warnings []string `json:"warnings"`
	Error    string   `json:"error"`
}

// parseRobotSpawn fails unless stdout is exactly one JSON object.
func parseRobotSpawn(t *testing.T, out string) robotSpawnResponse {
	t.Helper()
	var resp robotSpawnResponse
	decoder := json.NewDecoder(strings.NewReader(out))
	if err := decoder.Decode(&resp); err != nil {
		t.Fatalf("robot spawn stdout isn't JSON: %v\n%q", err, out)
	}
	if decoder.More() {
		t.Fatalf("robot spawn stdout holds more than one JSON value: %q", out)
	}
	return resp
}

func TestClosure_RobotSpawnWritesClaudeStopHook(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo1 := gitInitForTest(t, filepath.Join(env.projectsBase(), "one"))
	repo2 := gitInitForTest(t, filepath.Join(env.projectsBase(), "two"))
	// Codex trusts both folders, so the Codex agent brings no notice (Loop 7).
	env.writeCodexConfig(t, codexTrusted(repo1, repo2))

	resp := parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn=robottest", "--spawn-cc=1", "--spawn-cod=1", "--spawn-dir="+repo1))
	if !resp.Success || len(resp.Warnings) != 0 {
		t.Fatalf("response = %+v", resp)
	}
	claude := capture.waitForType(t, "claude", 1, 20*time.Second)[0]
	codex := capture.waitForType(t, "codex", 1, 20*time.Second)[0]
	entry := onlyNtmStopEntry(t, claude.Settings)
	if entry.Command != claudeconfig.StopHookCommand(helperBinary(t), repo1) {
		t.Fatalf("command = %q", entry.Command)
	}
	if codex.Dir != repo1 {
		t.Fatalf("codex ran in %q, want %q", codex.Dir, repo1)
	}

	name := claude.Env["AGENT_NAME"]
	if name == "" {
		t.Fatalf("robot-spawned Claude agent has no AGENT_NAME")
	}
	mail.addMessage(name, agentmail.InboxMessage{ID: 3, From: "HumanOverseer", Subject: "robot test"})
	out := env.runShell(t, repo1, entry.Command, "{}", "AGENT_NAME="+name, closureHelperModeEnv+"=argv", closureHelperArgsEnv+"=")
	if d := parseStopDecision(t, out); !strings.Contains(d.Reason, "from HumanOverseer: robot test") {
		t.Fatalf("hook output = %q", out)
	}
	assertTurnEndsUsed(t, mail, 1, repo1, name)

	resp = parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn=codonly", "--spawn-cod=1", "--spawn-dir="+repo2))
	if !resp.Success {
		t.Fatalf("codex-only response = %+v", resp)
	}
	capture.waitForType(t, "codex", 2, 20*time.Second)
	if _, err := os.Stat(filepath.Join(repo2, ".claude", "settings.local.json")); !os.IsNotExist(err) {
		t.Fatalf("codex-only spawn wrote a Claude file: %v", err)
	}
}

// addedAgentSession is a session spawned with one Claude agent, plus one added
// with ntm add.
type addedAgentSession struct {
	env          *closureEnv
	mail         *fakeAgentMail
	repo         string
	first, added launchedAgent
	addOutput    string
}

func setupAddedAgentSession(t *testing.T) addedAgentSession {
	t.Helper()
	s := addedAgentSession{mail: newFakeAgentMail(t), env: newClosureEnv(t)}
	s.env.useAgentMail(s.mail)
	s.env.privateTmux(t)
	capture := s.env.standInAgentConfig(t, "")
	s.repo = gitInitForTest(t, s.env.projectDir("addtest"))

	s.env.run(t, "execute", "spawn", "addtest", "--cc=1")
	s.first = capture.waitForAgents(t, 1, 20*time.Second)[0]
	s.addOutput = s.env.run(t, "execute", "add", "addtest", "--cc=1")
	for _, agent := range capture.waitForAgents(t, 2, 20*time.Second) {
		if agent.ID != s.first.ID {
			s.added = agent
		}
	}
	return s
}

func TestClosure_AddedAgentGetsIdentityAndHook(t *testing.T) {
	s := setupAddedAgentSession(t)

	name := s.added.Env["AGENT_NAME"]
	if name == "" || name == s.first.Env["AGENT_NAME"] {
		t.Fatalf("added AGENT_NAME = %q, first = %q", name, s.first.Env["AGENT_NAME"])
	}
	registry := s.env.loadSessionRegistry(t, "addtest", s.repo)
	if token := registry.RegistrationTokens[name]; token == "" || token != s.mail.token(name) {
		t.Fatalf("registry token for %s = %q, server issued %q", name, token, s.mail.token(name))
	}
	if registry.RegistrationTokens[s.first.Env["AGENT_NAME"]] == "" {
		t.Fatalf("registry lost the first agent: %+v", registry)
	}
	onlyNtmStopEntry(t, readSettingsFile(t, s.repo))
	onlyNtmStopEntry(t, s.added.Settings) // written before the added agent launched
	if !strings.Contains(s.addOutput, "Claude Stop hook written") {
		t.Fatalf("add output = %q", s.addOutput)
	}
}

func TestClosure_AddedAgentToldAlone(t *testing.T) {
	s := setupAddedAgentSession(t)
	firstName, addedName := s.first.Env["AGENT_NAME"], s.added.Env["AGENT_NAME"]
	if addedName == "" {
		t.Fatalf("added agent has no AGENT_NAME")
	}
	s.mail.addMessage(addedName, agentmail.InboxMessage{ID: 8, From: "HumanOverseer", Subject: "added agent test"})
	command := onlyNtmStopEntry(t, readSettingsFile(t, s.repo)).Command
	run := func(name string) string {
		return s.env.runShell(t, s.repo, command, "{}", "AGENT_NAME="+name, closureHelperModeEnv+"=argv", closureHelperArgsEnv+"=")
	}

	if out := run(firstName); out != "" {
		t.Fatalf("first agent was told: %q", out)
	}
	if d := parseStopDecision(t, run(addedName)); !strings.Contains(d.Reason, "from HumanOverseer: added agent test") ||
		!strings.Contains(d.Reason, fmt.Sprintf("agent_name %q", addedName)) {
		t.Fatalf("added agent reason = %q", d.Reason)
	}
	if out := run(addedName); out != "" {
		t.Fatalf("added agent told twice: %q", out)
	}
	// Loop 8: each run asked the turn-end check as its own agent.
	checks := s.mail.allTurnEnds()
	if len(checks) != 3 || checks[0].Request.FallbackAgentName != firstName ||
		checks[1].Request.FallbackAgentName != addedName || checks[2].Request.FallbackAgentName != addedName {
		t.Fatalf("turn-end checks = %+v, want %s then %s twice", checks, firstName, addedName)
	}
}

// TestClosure_AddUnderHomeWithBeadsUsesSessionFolder reproduces Sprint 6's
// first human test run (bd-nftwx): with the global beads store in the home
// folder and the project below it, ntm add launched in the home folder and
// wrote the Stop hook into ~/.claude.
func TestClosure_AddUnderHomeWithBeadsUsesSessionFolder(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	home := filepath.Dir(env.workDir) // projects_base is below it
	env.set("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("hometest"))

	env.run(t, "execute", "spawn", "hometest", "--cc=1")
	first := capture.waitForAgents(t, 1, 20*time.Second)[0]
	out := env.runWithStdinIn(t, repo, "", "execute", "add", "hometest", "--cc=1")
	var added launchedAgent
	for _, agent := range capture.waitForAgents(t, 2, 20*time.Second) {
		if agent.ID != first.ID {
			added = agent
		}
	}
	if added.Dir != repo {
		t.Fatalf("added agent ran in %q, want the session folder %q", added.Dir, repo)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("add wrote into the home folder's .claude: %v", err)
	}
	if want := "Claude Stop hook written: " + filepath.Join(repo, claudeconfig.LocalSettingsPath); !strings.Contains(out, want) {
		t.Fatalf("add output %q lacks %q", out, want)
	}
	if entry := onlyNtmStopEntry(t, readSettingsFile(t, repo)); entry.Command != claudeconfig.StopHookCommand(helperBinary(t), repo) {
		t.Fatalf("entry = %q", entry.Command)
	}
}

func TestAdd_AgentMailDownStillAdds(t *testing.T) {
	env := newClosureEnv(t) // AGENT_MAIL_URL is a closed port by default
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("downtest"))

	env.run(t, "execute", "spawn", "downtest", "--cc=1")
	first := capture.waitForAgents(t, 1, 20*time.Second)[0]
	out := env.run(t, "execute", "add", "downtest", "--cc=1")
	var added launchedAgent
	for _, agent := range capture.waitForAgents(t, 2, 20*time.Second) {
		if agent.ID != first.ID {
			added = agent
		}
	}
	if added.ID == "" || added.Env["AGENT_NAME"] != "" {
		t.Fatalf("added agent = %+v, want one launched with no AGENT_NAME", added)
	}
	if n := strings.Count(out, "Agent Mail unavailable; cc agent 2 added without a name"); n != 1 {
		t.Fatalf("warning count = %d in add output %q", n, out)
	}
	// The hook stays silent with no name, so it is still written.
	onlyNtmStopEntry(t, readSettingsFile(t, repo))
}

func TestAdd_CodexWritesNoClaudeFile(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("codtest"))

	env.run(t, "execute", "spawn", "codtest", "--cod=1")
	capture.waitForType(t, "codex", 1, 20*time.Second)
	out := env.run(t, "execute", "add", "codtest", "--cod=1")
	capture.waitForType(t, "codex", 2, 20*time.Second)
	if _, err := os.Stat(filepath.Join(repo, ".claude", "settings.local.json")); !os.IsNotExist(err) {
		t.Fatalf("a Codex add wrote a Claude settings file: %v", err)
	}
	if strings.Contains(out, "Agent Mail unavailable") {
		t.Fatalf("add warned with a live server: %q", out)
	}
}

const (
	stopHookOffConfig        = "\n[agent_mail]\nstop_hook_enabled = false\n"
	agentMailOffHookOnConfig = "\n[agent_mail]\nenabled = false\nstop_hook_enabled = true\n"
)

// assertNoSettingsFile fails if dir has a Claude local settings file.
func assertNoSettingsFile(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, claudeconfig.LocalSettingsPath)); !os.IsNotExist(err) {
		t.Fatalf("%s has a Claude settings file (stat err %v)", dir, err)
	}
}

func TestClosure_StopHookSwitchOffWritesNothing(t *testing.T) {
	cases := []struct {
		name, config string
		agents       int
		run          func(t *testing.T, env *closureEnv, session, repo string)
	}{
		{"spawn", stopHookOffConfig, 1, func(t *testing.T, env *closureEnv, session, repo string) {
			env.run(t, "execute", "spawn", session, "--cc=1")
		}},
		{"worktrees", stopHookOffConfig, 2, func(t *testing.T, env *closureEnv, session, repo string) {
			gitForTest(t, repo, "commit", "-q", "--allow-empty", "-m", "first")
			env.run(t, "execute", "spawn", session, "--cc=2", "--worktrees")
		}},
		{"robot", stopHookOffConfig, 1, func(t *testing.T, env *closureEnv, session, repo string) {
			if resp := parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn="+session, "--spawn-cc=1", "--spawn-dir="+repo)); !resp.Success {
				t.Fatalf("robot spawn = %+v", resp)
			}
		}},
		{"add", stopHookOffConfig, 2, func(t *testing.T, env *closureEnv, session, repo string) {
			env.run(t, "execute", "spawn", session, "--cc=1")
			env.run(t, "execute", "add", session, "--cc=1")
		}},
		{"agent mail off", agentMailOffHookOnConfig, 1, func(t *testing.T, env *closureEnv, session, repo string) {
			env.run(t, "execute", "spawn", session, "--cc=1")
		}},
		// Loop 7, Behavior 9: the switch also stops the Codex file and approval.
		{"codex spawn", stopHookOffConfig, 2, func(t *testing.T, env *closureEnv, session, repo string) {
			env.run(t, "execute", "spawn", session, "--cc=1", "--cod=1")
		}},
		{"codex robot", stopHookOffConfig, 1, func(t *testing.T, env *closureEnv, session, repo string) {
			resp := parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn="+session, "--spawn-cod=1", "--spawn-dir="+repo))
			if !resp.Success || len(resp.Warnings) != 0 {
				t.Fatalf("robot spawn = %+v", resp)
			}
		}},
		{"codex add", stopHookOffConfig, 2, func(t *testing.T, env *closureEnv, session, repo string) {
			env.run(t, "execute", "spawn", session, "--cod=1")
			env.run(t, "execute", "add", session, "--cod=1")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mail := newFakeAgentMail(t)
			env := newClosureEnv(t)
			env.useAgentMail(mail)
			env.privateTmux(t)
			capture := env.standInAgentConfig(t, tc.config)
			session := "offtest"
			repo := gitInitForTest(t, env.projectDir(session))

			tc.run(t, env, session, repo)
			for _, agent := range capture.waitForAgents(t, tc.agents, 30*time.Second) {
				if agent.Settings != nil || agent.SettingsRaw != "" {
					t.Fatalf("agent in %s launched with settings %q", agent.Dir, agent.SettingsRaw)
				}
				assertNoSettingsFile(t, agent.Dir)
				if agent.CodexHooks != nil {
					t.Fatalf("agent in %s launched with Codex hooks %v", agent.Dir, agent.CodexHooks)
				}
			}
			assertNoSettingsFile(t, repo)
			if n := countExcludeLines(t, repo, claudeconfig.LocalSettingsPath); n != 0 {
				t.Fatalf("exclude lines = %d, want 0", n)
			}
			if _, err := os.Stat(filepath.Join(repo, claudeconfig.CodexHooksPath)); !os.IsNotExist(err) {
				t.Fatalf("Codex hook file written with the switch off: %v", err)
			}
			if _, err := os.Stat(filepath.Join(env.codexHome(), "config.toml")); !os.IsNotExist(err) {
				t.Fatalf("Codex config written with the switch off: %v", err)
			}
		})
	}
}

func TestInstallClaudeStopHookIfActive_OffThenOn(t *testing.T) {
	dir := t.TempDir()
	if _, err := claudeconfig.InstallStopHook(dir, "/old/ntm", dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, claudeconfig.LocalSettingsPath)
	before := mustReadFile(t, path)

	off, on := config.Default(), config.Default()
	disabled := false
	off.AgentMail.StopHookEnabled = &disabled
	installStopHookIfActive(off, AgentTypeClaude, dir, dir, nil)
	if after := mustReadFile(t, path); !bytes.Equal(after, before) {
		t.Fatalf("switch off changed the file:\nbefore %s\nafter  %s", before, after)
	}

	installStopHookIfActive(on, AgentTypeClaude, dir, dir, nil)
	entry := onlyNtmStopEntry(t, readSettingsFile(t, dir))
	if entry.Command != claudeconfig.StopHookCommand(helperBinary(t), dir) {
		t.Fatalf("after switching on, command = %q", entry.Command)
	}
	installStopHookIfActive(on, AgentTypeClaude, dir, dir, nil)
	onlyNtmStopEntry(t, readSettingsFile(t, dir))
}

// TestInstallStopHookIfActive_CodexOffThenOn: the switch also covers the
// Codex file and its approval. (Loop 7, Behavior 9)
func TestInstallStopHookIfActive_CodexOffThenOn(t *testing.T) {
	dir := t.TempDir()
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	off, on := config.Default(), config.Default()
	disabled := false
	off.AgentMail.StopHookEnabled = &disabled

	notices := codexHookNotices{}
	installStopHookIfActive(off, AgentTypeCodex, dir, dir, notices)
	if _, err := os.Stat(filepath.Join(dir, claudeconfig.CodexHooksPath)); !os.IsNotExist(err) {
		t.Fatalf("switch off wrote the Codex file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(codexHome, "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("switch off wrote Codex's config: %v", err)
	}
	if len(notices) != 0 {
		t.Fatalf("switch off gave notices: %v", notices)
	}

	installStopHookIfActive(on, AgentTypeCodex, dir, dir, notices)
	hooksPath := filepath.Join(dir, claudeconfig.CodexHooksPath)
	command := claudeconfig.StopHookCommand(helperBinary(t), dir)
	if approval, err := claudeconfig.CodexHookApproval(codexHome, hooksPath, command); err != nil || approval.State != claudeconfig.ApprovalGranted {
		t.Fatalf("approval = %+v, %v", approval, err)
	}
	if len(notices) != 1 || !strings.Contains(notices[hooksPath], "trust "+dir) {
		t.Fatalf("notices = %v, want the folder trust notice", notices)
	}
}

func TestClosure_StopHookSwitchOffIsSilent(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.writeConfig(t, stopHookOffConfig)
	command := claudeconfig.StopHookCommand(helperBinary(t), env.workDir)

	out := env.runShell(t, env.workDir, command, "{}", "AGENT_NAME=BlueLake", closureHelperModeEnv+"=argv", closureHelperArgsEnv+"=")
	if out != "" {
		t.Fatalf("switched-off hook printed %q", out)
	}
	if calls := mail.allCalls(); len(calls) != 0 {
		t.Fatalf("switched-off hook called Agent Mail: %+v", calls)
	}
	if data, err := os.ReadFile(filepath.Join(env.dataDir(), "ntm", "logs", agentHookLogName)); err == nil && len(strings.TrimSpace(string(data))) != 0 {
		t.Fatalf("switched-off hook logged: %s", data)
	}
}

// helperBinary is the binary helpers run, which a spawn in a helper writes
// into the hook command.
func helperBinary(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClosure_StopHookSkipsReadMail(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 41, From: "RedStone", Subject: "already read", ReadAt: &agentmail.FlexTime{Time: time.Now()}})
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 44, From: "RedStone", Subject: "please ack", AckRequired: true})
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.set("AGENT_NAME", "BlueLake")

	// Loop 8: Agent Mail picks the unread mail; the hook prints its answer as
	// it is, so the read message stays out.
	decision := parseStopDecision(t, env.runWithStdin(t, "{}", "execute", "agent-hook", "stop", "--project", env.workDir))
	want := fakeReminder("BlueLake", env.workDir, []agentmail.InboxMessage{{ID: 44, From: "RedStone", Subject: "please ack"}})
	if decision.Reason != want {
		t.Fatalf("reason = %q, want %q", decision.Reason, want)
	}
}

// --- Loop 7: Codex turn-end hook ---

// codexHooksAt reads a folder's .codex/hooks.json.
func codexHooksAt(t *testing.T, dir string) map[string]any {
	t.Helper()
	var hooks map[string]any
	if err := json.Unmarshal(mustReadFile(t, filepath.Join(dir, claudeconfig.CodexHooksPath)), &hooks); err != nil {
		t.Fatalf("Codex hook file isn't JSON: %v", err)
	}
	return hooks
}

func assertCodexHooksNotInGitStatus(t *testing.T, dir string) {
	t.Helper()
	if status := gitForTest(t, dir, "status", "--porcelain", "--untracked-files=all"); strings.Contains(status, "hooks.json") {
		t.Fatalf("git status lists the Codex hook file:\n%s", status)
	}
}

// Loop 7, Behavior 8 (and 12, approved and trusted): ntm spawn writes one
// Codex entry before launch, keeps the project's other entries, saves the
// approval, and says nothing more.
func TestClosure_SpawnWritesCodexStopHookBeforeLaunch(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("codexhook"))
	writeFile(t, filepath.Join(repo, claudeconfig.CodexHooksPath), `{"description":"team","hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"./check.sh"}]}],"Stop":[{"hooks":[{"type":"command","command":"echo done"}]}]}}`)
	userConfig := "# my settings\nmodel = \"gpt-6.1-sol\"\n\n" + codexTrusted(repo)
	env.writeCodexConfig(t, userConfig)

	out := env.run(t, "execute", "spawn", "codexhook", "--cod=1")
	launched := capture.waitForType(t, "codex", 1, 20*time.Second)[0]

	entry := onlyNtmStopEntry(t, launched.CodexHooks)
	if entry.Command != claudeconfig.StopHookCommand(helperBinary(t), repo) || entry.Timeout != claudeconfig.StopHookTimeoutSeconds {
		t.Fatalf("entry = %+v", entry)
	}
	if len(stopEntries(t, launched.CodexHooks)) != 2 || launched.CodexHooks["description"] != "team" {
		t.Fatalf("other entries dropped: %v", launched.CodexHooks)
	}
	if hooks, _ := launched.CodexHooks["hooks"].(map[string]any); hooks["PreToolUse"] == nil {
		t.Fatalf("PreToolUse dropped: %v", launched.CodexHooks)
	}
	assertNoIssuedTokens(t, mail, filepath.Join(repo, claudeconfig.CodexHooksPath))
	assertCodexHooksNotInGitStatus(t, repo)
	assertCodexApproved(t, env, repo, repo)
	config := string(mustReadFile(t, filepath.Join(env.codexHome(), "config.toml")))
	if !strings.HasPrefix(config, userConfig) {
		t.Fatalf("your Codex settings changed:\n%s", config)
	}
	if strings.Count(out, "Codex Stop hook written") != 1 || strings.Contains(out, "Codex will ask") || strings.Contains(out, "not approved") {
		t.Fatalf("spawn output = %q", out)
	}

	env.run(t, "execute", "kill", "codexhook", "--force")
	env.run(t, "execute", "spawn", "codexhook", "--cod=1")
	capture.waitForType(t, "codex", 2, 20*time.Second)
	onlyNtmStopEntry(t, codexHooksAt(t, repo))
	if n := countExcludeLines(t, repo, claudeconfig.CodexHooksPath); n != 1 {
		t.Fatalf("exclude lines = %d, want 1", n)
	}
	if again := string(mustReadFile(t, filepath.Join(env.codexHome(), "config.toml"))); again != config {
		t.Fatalf("a second spawn changed Codex's config:\n%s", again)
	}
}

// Loop 7, Behaviors 8 and 12: each worktree gets its own Codex file with the
// main project key and its own approval, and one notice per folder Codex
// hasn't trusted.
func TestClosure_WorktreeSpawnCodexHooksUseMainProject(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("codwt"))
	gitForTest(t, repo, "commit", "-q", "--allow-empty", "-m", "first")

	out := env.run(t, "execute", "spawn", "codwt", "--cod=2", "--worktrees")
	agents := capture.waitForType(t, "codex", 2, 30*time.Second)
	seen := map[string]bool{}
	for _, a := range agents {
		if a.Dir == repo || seen[a.Dir] {
			t.Fatalf("agent didn't run in its own worktree: %s", a.Dir)
		}
		seen[a.Dir] = true
		if entry := onlyNtmStopEntry(t, a.CodexHooks); entry.Command != claudeconfig.StopHookCommand(helperBinary(t), repo) {
			t.Fatalf("%s: command %q", a.Dir, entry.Command)
		}
		assertCodexApproved(t, env, a.Dir, repo)
		assertCodexHooksNotInGitStatus(t, a.Dir)
		if !strings.Contains(out, "Codex will ask you to trust "+a.Dir) {
			t.Fatalf("no trust notice for %s in %q", a.Dir, out)
		}
	}
	if n := strings.Count(out, "Codex will ask you to trust"); n != 2 {
		t.Fatalf("trust notices = %d, want 2: %q", n, out)
	}
	if _, err := os.Stat(filepath.Join(repo, claudeconfig.CodexHooksPath)); !os.IsNotExist(err) {
		t.Fatalf("main folder got a Codex hook file: %v", err)
	}
}

// Loop 7, Behaviors 8 and 12: robot spawn writes both tools' files, saves the
// Codex approval, and reports a folder notice once in warnings.
func TestClosure_RobotSpawnWritesBothHookFiles(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo1 := gitInitForTest(t, filepath.Join(env.projectsBase(), "one"))
	repo2 := gitInitForTest(t, filepath.Join(env.projectsBase(), "two"))
	env.writeCodexConfig(t, codexTrusted(repo1))

	resp := parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn=mixed", "--spawn-cc=1", "--spawn-cod=2", "--spawn-dir="+repo1))
	if !resp.Success || len(resp.Warnings) != 0 {
		t.Fatalf("response = %+v", resp)
	}
	claude := capture.waitForType(t, "claude", 1, 20*time.Second)[0]
	codex := capture.waitForType(t, "codex", 2, 20*time.Second)
	want := claudeconfig.StopHookCommand(helperBinary(t), repo1)
	if entry := onlyNtmStopEntry(t, claude.Settings); entry.Command != want {
		t.Fatalf("Claude command = %q", entry.Command)
	}
	for _, a := range codex {
		if entry := onlyNtmStopEntry(t, a.CodexHooks); entry.Command != want {
			t.Fatalf("Codex command = %q", entry.Command)
		}
	}
	assertCodexApproved(t, env, repo1, repo1)

	resp = parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn=untrusted", "--spawn-cod=2", "--spawn-dir="+repo2))
	if !resp.Success || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "Codex will ask you to trust "+repo2) {
		t.Fatalf("untrusted response = %+v", resp)
	}
	assertCodexApproved(t, env, repo2, repo2)
}

// Loop 7, Behavior 8: ntm add writes the Codex entry before the added agent
// launches, and creates Codex's config when there's none.
func TestClosure_AddedCodexAgentGetsHook(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("codadd"))

	env.run(t, "execute", "spawn", "codadd", "--cc=1")
	first := capture.waitForType(t, "claude", 1, 20*time.Second)[0]
	if _, err := os.Stat(filepath.Join(repo, claudeconfig.CodexHooksPath)); !os.IsNotExist(err) {
		t.Fatalf("a Claude-only spawn wrote the Codex file: %v", err)
	}
	out := env.run(t, "execute", "add", "codadd", "--cod=1")
	added := capture.waitForType(t, "codex", 1, 20*time.Second)[0]
	if added.ID == first.ID {
		t.Fatal("no Codex agent was added")
	}
	onlyNtmStopEntry(t, added.CodexHooks) // written before the added agent launched
	assertCodexApproved(t, env, repo, repo)
	if !strings.Contains(out, "Codex Stop hook written") || strings.Count(out, "Codex will ask you to trust "+repo) != 1 {
		t.Fatalf("add output = %q", out)
	}
}

// Loop 7, Behaviors 7 and 10: a Codex hook file ntm can't or mustn't write
// gives a warning naming it, stays as it was, and the agent still launches.
func TestClosure_SpawnCodexHookFailuresStillLaunch(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")

	bad := gitInitForTest(t, env.projectDir("codbad"))
	writeFile(t, filepath.Join(bad, claudeconfig.CodexHooksPath), `{"hooks": `)
	asFile := gitInitForTest(t, env.projectDir("codfile"))
	writeFile(t, filepath.Join(asFile, ".codex"), "a file")
	committed := gitInitForTest(t, env.projectDir("codcommit"))
	writeFile(t, filepath.Join(committed, claudeconfig.CodexHooksPath), `{"hooks":{}}`)
	gitForTest(t, committed, "add", claudeconfig.CodexHooksPath)
	gitForTest(t, committed, "commit", "-q", "-m", "team hooks")

	for i, tc := range []struct{ session, dir, file, content, reason string }{
		{"codbad", bad, filepath.Join(bad, claudeconfig.CodexHooksPath), `{"hooks": `, "can't be parsed"},
		{"codfile", asFile, filepath.Join(asFile, ".codex"), "a file", ".codex"},
		{"codcommit", committed, filepath.Join(committed, claudeconfig.CodexHooksPath), `{"hooks":{}}`, "committed to git"},
	} {
		out := env.run(t, "execute", "spawn", tc.session, "--cod=1")
		capture.waitForType(t, "codex", i+1, 20*time.Second)
		if !strings.Contains(out, "Codex Stop hook not written in "+tc.dir) || !strings.Contains(out, tc.reason) {
			t.Fatalf("%s: spawn output = %q", tc.session, out)
		}
		if got := string(mustReadFile(t, tc.file)); got != tc.content {
			t.Fatalf("%s: %s changed to %q", tc.session, tc.file, got)
		}
	}
	assertCodexHooksNotInGitStatus(t, committed) // a change to the committed file would show as modified
	if _, err := os.Stat(filepath.Join(env.codexHome(), "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("an approval was saved for a hook that wasn't written: %v", err)
	}

	resp := parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn=codbadrobot", "--spawn-cod=1", "--spawn-dir="+bad))
	if !resp.Success || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "Codex Stop hook not written") {
		t.Fatalf("robot response = %+v", resp)
	}
	capture.waitForType(t, "codex", 4, 20*time.Second)
}

// Loop 7, Behavior 12: spawn saves the approval for ntm's entry, and tells
// you once per file when it couldn't or when you turned the hook off.
func TestClosure_SpawnApprovesCodexHook(t *testing.T) {
	setup := func(t *testing.T, session string) (*closureEnv, *agentCapture, string, string) {
		t.Helper()
		mail := newFakeAgentMail(t)
		env := newClosureEnv(t)
		env.useAgentMail(mail)
		env.privateTmux(t)
		capture := env.standInAgentConfig(t, "")
		repo := gitInitForTest(t, env.projectDir(session))
		return env, capture, repo, filepath.Join(repo, claudeconfig.CodexHooksPath)
	}
	stateKey := func(hooksPath string) string { return fmt.Sprintf("[hooks.state.%q]\n", hooksPath+":stop:0:0") }

	t.Run("no config, two agents, one notice", func(t *testing.T) {
		env, capture, repo, _ := setup(t, "codnew")
		out := env.run(t, "execute", "spawn", "codnew", "--cod=2")
		capture.waitForType(t, "codex", 2, 20*time.Second)
		assertCodexApproved(t, env, repo, repo)
		if n := strings.Count(out, "Codex will ask you to trust "+repo); n != 1 {
			t.Fatalf("trust notices = %d: %q", n, out)
		}
	})

	t.Run("older approval is replaced", func(t *testing.T) {
		env, capture, repo, hooksPath := setup(t, "codold")
		env.writeCodexConfig(t, codexTrusted(repo)+stateKey(hooksPath)+"trusted_hash = \"sha256:old\"\n")
		out := env.run(t, "execute", "spawn", "codold", "--cod=1")
		capture.waitForType(t, "codex", 1, 20*time.Second)
		assertCodexApproved(t, env, repo, repo)
		if strings.Contains(out, "Codex will ask") || strings.Contains(out, "not approved") {
			t.Fatalf("spawn output = %q", out)
		}
		if config := string(mustReadFile(t, filepath.Join(env.codexHome(), "config.toml"))); strings.Contains(config, "sha256:old") {
			t.Fatalf("old hash kept:\n%s", config)
		}
	})

	t.Run("unparseable config", func(t *testing.T) {
		env, capture, repo, _ := setup(t, "codbadcfg")
		env.writeCodexConfig(t, "[[[")
		out := env.run(t, "execute", "spawn", "codbadcfg", "--cod=1")
		capture.waitForType(t, "codex", 1, 20*time.Second)
		if !strings.Contains(out, "Codex hook not approved in "+repo) || !strings.Contains(out, "Trust all and continue") {
			t.Fatalf("spawn output = %q", out)
		}
		if got := string(mustReadFile(t, filepath.Join(env.codexHome(), "config.toml"))); got != "[[[" {
			t.Fatalf("Codex config changed to %q", got)
		}
		resp := parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn=codbadcfgrobot", "--spawn-cod=2", "--spawn-dir="+repo))
		if !resp.Success || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], "Codex hook not approved in "+repo) {
			t.Fatalf("robot response = %+v", resp)
		}
	})

	t.Run("turned off in /hooks", func(t *testing.T) {
		env, capture, repo, hooksPath := setup(t, "codoff")
		config := codexTrusted(repo) + stateKey(hooksPath) + "enabled = false\n"
		env.writeCodexConfig(t, config)
		out := env.run(t, "execute", "spawn", "codoff", "--cod=1")
		capture.waitForType(t, "codex", 1, 20*time.Second)
		if !strings.Contains(out, "turned off in /hooks for "+repo) {
			t.Fatalf("spawn output = %q", out)
		}
		if got := string(mustReadFile(t, filepath.Join(env.codexHome(), "config.toml"))); got != config {
			t.Fatalf("Codex config changed to %q", got)
		}
	})
}

func TestMain_IsolatesCodexHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	if dir := claudeconfig.CodexHomeDir(); dir == filepath.Join(home, ".codex") {
		t.Fatalf("CLI tests would write the real Codex config: %s", dir)
	}
}

// Loop 7, Behavior 20 (corrected after Sprint 2's human test): Codex 0.164
// still asks "Trust this folder?" in a new folder with ntm's real flag, so
// spawn, add and robot spawn tell you once, with what to press.
func TestClosure_SpawnTrustNoticeWithCodexBypassFlag(t *testing.T) {
	const flag = "--dangerously-bypass-approvals-and-sandbox"
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfigCodexArgs(t, "", flag)
	repo := gitInitForTest(t, env.projectDir("codtrusts"))
	notice := func(dir string) string {
		return "Codex will ask you to trust " + dir + " on first launch; press Enter to accept."
	}

	out := env.run(t, "execute", "spawn", "codtrusts", "--cod=1")
	capture.waitForType(t, "codex", 1, 20*time.Second)
	if strings.Count(out, notice(repo)) != 1 {
		t.Fatalf("spawn output has no trust notice with the bypass flag: %q", out)
	}
	assertCodexApproved(t, env, repo, repo)

	addOut := env.run(t, "execute", "add", "codtrusts", "--cod=1")
	capture.waitForType(t, "codex", 2, 20*time.Second)
	if strings.Count(addOut, notice(repo)) != 1 {
		t.Fatalf("add output = %q", addOut)
	}

	other := gitInitForTest(t, filepath.Join(env.projectsBase(), "robottrusts"))
	resp := parseRobotSpawn(t, env.run(t, "execute", "--robot-spawn=robottrusts", "--spawn-cod=1", "--spawn-dir="+other))
	if !resp.Success || len(resp.Warnings) != 1 || !strings.Contains(resp.Warnings[0], notice(other)) {
		t.Fatalf("robot response = %+v", resp)
	}
	assertCodexApproved(t, env, other, other)

	// Once Codex has trusted the folder, there's nothing to tell.
	env.writeCodexConfig(t, string(mustReadFile(t, filepath.Join(env.codexHome(), "config.toml")))+"\n"+codexTrusted(repo))
	again := env.run(t, "execute", "add", "codtrusts", "--cod=1")
	capture.waitForType(t, "codex", 4, 20*time.Second)
	if strings.Contains(again, "Codex will ask") {
		t.Fatalf("trusted folder still got a notice: %q", again)
	}
}

// codexStopInput is Codex 0.167's real Stop input (evidence run, paths
// changed), with stop_hook_active set.
func codexStopInput(t *testing.T, active bool) string {
	t.Helper()
	var input map[string]any
	if err := json.Unmarshal(mustReadFile(t, filepath.Join("testdata", "codex_stop_input.json")), &input); err != nil {
		t.Fatal(err)
	}
	input["stop_hook_active"] = active
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// assertCodexStopOutput fails unless out is one JSON object that Codex's
// stop.command.output schema accepts (testdata/codex_stop_output_schema.json),
// including Codex's rule that a block needs a reason.
func assertCodexStopOutput(t *testing.T, out string) map[string]any {
	t.Helper()
	var schema struct {
		AdditionalProperties bool `json:"additionalProperties"`
		Properties           map[string]struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(mustReadFile(t, filepath.Join("testdata", "codex_stop_output_schema.json")), &schema); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(out))
	var got map[string]any
	if err := decoder.Decode(&got); err != nil || decoder.More() {
		t.Fatalf("stdout isn't one JSON object (%v): %q", err, out)
	}
	for key, value := range got {
		prop, ok := schema.Properties[key]
		if !ok {
			t.Fatalf("Codex's schema has no field %q (additionalProperties is false): %q", key, out)
		}
		switch prop.Type {
		case "string":
			s, ok := value.(string)
			if !ok || (len(prop.Enum) > 0 && !slices.Contains(prop.Enum, s)) {
				t.Fatalf("field %q = %v doesn't fit Codex's schema", key, value)
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				t.Fatalf("field %q = %v isn't a boolean", key, value)
			}
		}
	}
	if got["decision"] == "block" {
		if reason, _ := got["reason"].(string); reason == "" {
			t.Fatalf("block without a reason: %q", out)
		}
	}
	return got
}

// Loop 7, Behavior 14: Codex's full Stop input parses, and its loop guard is
// read.
func TestReadTurnEndInput_CodexStop(t *testing.T) {
	for _, active := range []bool{false, true} {
		got, ok := readTurnEndInput(strings.NewReader(codexStopInput(t, active)))
		if !ok || got.StopHookActive != active {
			t.Fatalf("active %v: ok %v, got %+v", active, ok, got)
		}
	}
	withNulls := `{"session_id":"s","turn_id":"t","transcript_path":null,"cwd":"/p","hook_event_name":"Stop","model":"m","permission_mode":"default","stop_hook_active":false,"last_assistant_message":null}`
	if got, ok := readTurnEndInput(strings.NewReader(withNulls)); !ok || got.StopHookActive {
		t.Fatalf("null fields: ok %v, got %+v", ok, got)
	}
}

// Loop 7, Behavior 14 property: any Codex Stop input built from its fields
// parses, and keeps stop_hook_active.
func TestReadTurnEndInput_CodexStopProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		active := rapid.Bool().Draw(rt, "active")
		input := map[string]any{"stop_hook_active": active, "hook_event_name": "Stop"}
		for _, field := range []string{"session_id", "turn_id", "cwd", "model", "permission_mode"} {
			if rapid.Bool().Draw(rt, "has-"+field) {
				input[field] = rapid.String().Draw(rt, field)
			}
		}
		for _, field := range []string{"transcript_path", "last_assistant_message"} {
			if rapid.Bool().Draw(rt, "null-"+field) {
				input[field] = nil
			} else {
				input[field] = hostileTextGen().Draw(rt, field)
			}
		}
		data, err := json.Marshal(input)
		if err != nil {
			rt.Fatal(err)
		}
		got, ok := readTurnEndInput(bytes.NewReader(data))
		if !ok || got.StopHookActive != active {
			rt.Fatalf("input %s: ok %v, active %v", data, ok, got.StopHookActive)
		}
	})
}

// Loop 7, Behavior 14: Codex's second stop in a row (stop_hook_active true)
// is silent and calls nothing.
func TestRunAgentHookStop_CodexLoopGuard(t *testing.T) {
	mail := newFakeAgentMail(t)
	mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
	withHookTestEnv(t, mail, "BlueLake")
	var out bytes.Buffer
	runAgentHookStop(strings.NewReader(codexStopInput(t, true)), &out, "/proj")
	if out.Len() != 0 || len(mail.allCalls()) != 0 {
		t.Fatalf("printed %q, calls %+v", out.String(), mail.allCalls())
	}
	runAgentHookStop(strings.NewReader(codexStopInput(t, false)), &out, "/proj")
	assertCodexStopOutput(t, out.String())
}

// wantStopOutput is the exact stdout for a block decision with reason.
func wantStopOutput(t *testing.T, reason string) string {
	t.Helper()
	encoded, err := json.Marshal(reason)
	if err != nil {
		t.Fatal(err)
	}
	return `{"decision":"block","reason":` + string(encoded) + "}\n"
}

// Loop 7, Behavior 16: the hook's output is exactly {"decision","reason"} and
// a newline, the form both Claude Code and Codex read. No field is added for
// either tool. Loop 8, Behavior 13: the reason is Agent Mail's reminder text.
func TestRunAgentHookStop_OutputBytesUnchanged(t *testing.T) {
	for name, input := range map[string]string{"claude": "{}", "codex": ""} {
		mail := newFakeAgentMail(t)
		msg := agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"}
		mail.addMessage("BlueLake", msg)
		withHookTestEnv(t, mail, "BlueLake")
		if name == "codex" {
			input = codexStopInput(t, false)
		}
		var out bytes.Buffer
		runAgentHookStop(strings.NewReader(input), &out, "/proj")
		text := out.String()
		if want := wantStopOutput(t, fakeReminder("BlueLake", "/proj", []agentmail.InboxMessage{msg})); text != want {
			t.Fatalf("%s: output = %q, want %q", name, text, want)
		}
		if got := assertCodexStopOutput(t, text); len(got) != 2 {
			t.Fatalf("%s: fields = %v, want decision and reason only", name, got)
		}
	}
}

// Loop 8, Behavior 13: the hook asks Agent Mail's turn-end check, as
// ntm_stop_hook, with the tool and session from its input, the agent's name
// as the fallback and the project, and prints Agent Mail's reminder. It
// fetches no inbox and claims nothing itself. The other statuses print
// nothing.
func TestRunAgentHookStop_UsesTurnEndCheck(t *testing.T) {
	for _, tc := range []struct {
		tool, input, session string
	}{
		{"claude", `{"session_id":"claude-session-1","stop_hook_active":false}`, "claude-session-1"},
		{"codex", "", "01a1c5b7-a509-7c20-8fc4-5371cceda941"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			mail := newFakeAgentMail(t)
			msg := agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"}
			mail.addMessage("BlueLake", msg)
			withHookTestEnv(t, mail, "BlueLake")
			input := tc.input
			if tc.tool == "codex" {
				input = codexStopInput(t, false)
			}

			var out bytes.Buffer
			runAgentHookStop(strings.NewReader(input), &out, "/proj")
			if want := wantStopOutput(t, fakeReminder("BlueLake", "/proj", []agentmail.InboxMessage{msg})); out.String() != want {
				t.Fatalf("output = %q, want %q", out.String(), want)
			}
			calls := mail.allTurnEnds()
			want := agentmail.TurnEndCheckRequest{
				ProjectKey: "/proj", Tool: tc.tool, SessionID: tc.session,
				FallbackAgentName: "BlueLake", ToldBy: agentmail.ToldByNtmStopHook,
			}
			if len(calls) != 1 || calls[0].Request != want {
				t.Fatalf("turn-end requests = %+v, want one %+v", calls, want)
			}
			if n, ok := mail.notice("BlueLake", 42); !ok || n.ToldBy != agentmail.ToldByNtmStopHook {
				t.Fatalf("claim on 42 = %+v, %v; want ntm_stop_hook", n, ok)
			}
			if calls := mail.allCalls(); len(calls) != 0 {
				t.Fatalf("MCP calls = %+v, want none: the hook must not fetch the inbox", calls)
			}

			out.Reset()
			runAgentHookStop(strings.NewReader(input), &out, "/proj")
			if out.Len() != 0 || len(mail.allTurnEnds()) != 2 {
				t.Fatalf("nothing_new: printed %q after %d checks", out.String(), len(mail.allTurnEnds()))
			}
			for _, status := range []string{agentmail.TurnEndStatusDisabled, agentmail.TurnEndStatusNoAgent} {
				mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 43, From: "RedStone", Subject: "unseen"})
				mail.answerTurnEnd(status)
				runAgentHookStop(strings.NewReader(input), &out, "/proj")
				if out.Len() != 0 {
					t.Fatalf("%s: printed %q", status, out.String())
				}
			}
		})
	}
}

// Loop 7, Behavior 17: with Codex's input, problems stay silent as for
// Claude, and a store failure still tells the agent.
func TestAgentHookStop_CodexInputFailsOpen(t *testing.T) {
	t.Run("agent mail down", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		withHookTestEnv(t, mail, "BlueLake")
		t.Setenv("AGENT_MAIL_URL", closureClosedAgentMailURL)
		logs := captureSlog(t)
		var out bytes.Buffer
		runAgentHookStop(strings.NewReader(codexStopInput(t, false)), &out, "/proj")
		if out.Len() != 0 || logs.count("agent hook: turn-end check failed") != 1 {
			t.Fatalf("printed %q, logs %q", out.String(), logs.buf.String())
		}
	})
	t.Run("no agent name", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
		withHookTestEnv(t, mail, "")
		t.Setenv("MCP_AGENT_MAIL_AGENT_NAME", "")
		t.Setenv("TMUX_PANE", "")
		input := codexStopInput(t, false) // read before leaving the package folder
		t.Chdir(t.TempDir())
		logs := captureSlog(t)
		var out bytes.Buffer
		runAgentHookStop(strings.NewReader(input), &out, "/proj")
		if out.Len() != 0 || len(mail.allCalls()) != 0 || logs.count("agent hook: no agent name") != 1 {
			t.Fatalf("printed %q, calls %+v, logs %q", out.String(), mail.allCalls(), logs.buf.String())
		}
	})
	t.Run("store down still tells", func(t *testing.T) {
		mail := newFakeAgentMail(t)
		mail.addMessage("BlueLake", agentmail.InboxMessage{ID: 42, From: "RedStone", Subject: "hi"})
		withHookTestEnv(t, mail, "BlueLake")
		blockStateDB(t)
		var out bytes.Buffer
		runAgentHookStop(strings.NewReader(codexStopInput(t, false)), &out, "/proj")
		if got := assertCodexStopOutput(t, out.String()); !strings.Contains(got["reason"].(string), "from RedStone: hi") {
			t.Fatalf("printed %q", out.String())
		}
	})
}

// Loop 7, Behavior 15: the command spawn wrote into .codex/hooks.json, run the
// way Codex runs it, tells the agent about new mail in Codex's output form,
// and the next turn end is silent. In a worktree it fetches as the main
// project.
func TestClosure_WrittenCodexHookCommandTellsAgent(t *testing.T) {
	mail := newFakeAgentMail(t)
	env := newClosureEnv(t)
	env.useAgentMail(mail)
	env.privateTmux(t)
	capture := env.standInAgentConfig(t, "")
	repo := gitInitForTest(t, env.projectDir("codpush"))
	wtRepo := gitInitForTest(t, env.projectDir("codpushwt"))
	gitForTest(t, wtRepo, "commit", "-q", "--allow-empty", "-m", "first")

	env.run(t, "execute", "spawn", "codpush", "--cod=1")
	env.run(t, "execute", "spawn", "codpushwt", "--cod=1", "--worktrees")
	agents := capture.waitForType(t, "codex", 2, 30*time.Second)
	sawWorktree := false
	for i, a := range agents {
		project := repo
		if a.Dir != repo {
			project, sawWorktree = wtRepo, true
		}
		name := a.Env["AGENT_NAME"]
		if name == "" || mail.token(name) == "" {
			t.Fatalf("%s: name %q, token %q", a.Dir, name, mail.token(name))
		}
		id := 91 + i
		mail.addMessage(name, agentmail.InboxMessage{ID: id, From: "GreenCastle", Subject: "deploy plan"})
		command := onlyNtmStopEntry(t, a.CodexHooks).Command
		run := func() string {
			return env.runShell(t, a.Dir, command, codexStopInput(t, false), "AGENT_NAME="+name, closureHelperModeEnv+"=argv", closureHelperArgsEnv+"=")
		}
		got := assertCodexStopOutput(t, run())
		reason, _ := got["reason"].(string)
		if got["decision"] != "block" || !strings.Contains(reason, fmt.Sprintf("[#%d] from GreenCastle: deploy plan", id)) ||
			!strings.Contains(reason, fmt.Sprintf("project_key %q", project)) {
			t.Fatalf("%s: hook output = %v", a.Dir, got)
		}
		if again := run(); again != "" {
			t.Fatalf("%s: second turn end printed %q", a.Dir, again)
		}
	}
	if !sawWorktree {
		t.Fatalf("no agent ran in a worktree: %+v", agents)
	}
}
