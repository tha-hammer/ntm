package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/config"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
	"github.com/Dicklesworthstone/ntm/internal/state"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// Live closure tests start a real Agent Mail server from a local checkout and
// drive it through ntm. They are skipped under -short and fail (never skip)
// when the checkout or its virtualenv is missing.

const (
	// liveAgentMailRepoEnv overrides where the Agent Mail checkout lives.
	liveAgentMailRepoEnv = "NTM_AGENT_MAIL_REPO"

	liveAgentMailReadyTimeout = 30 * time.Second
	liveAgentMailCallTimeout  = 10 * time.Second
	liveAgentMailLogTailBytes = 4000
)

// liveAgentMail is one running Agent Mail server owned by a test.
type liveAgentMail struct {
	BaseURL string // http://127.0.0.1:<port>
	MCPURL  string // BaseURL + "/mcp/"
	Token   string // bearer token the server requires
	LogPath string
	DBPath  string // the server's SQLite file; tests only read it, to observe stored values
	Repo    string // the Agent Mail checkout the server runs from

	client *agentmail.Client
}

// liveAgentMailRepo is the Agent Mail checkout: NTM_AGENT_MAIL_REPO, else
// ~/Dev/mcp_agent_mail.
func liveAgentMailRepo(t *testing.T) string {
	t.Helper()
	if repo := os.Getenv(liveAgentMailRepoEnv); repo != "" {
		return repo
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("find home folder for the Agent Mail checkout: %v", err)
	}
	return filepath.Join(home, "Dev", "mcp_agent_mail")
}

// storedToldBy reads the told_by Agent Mail saved for one message and
// recipient, straight from the server's database (read-only observation).
// A message with no notice row has told nobody, so it reads as "".
func (m *liveAgentMail) storedToldBy(t *testing.T, messageID int64, agent string) string {
	t.Helper()
	db, err := sql.Open(sqliteutil.DriverName, sqliteutil.FileDSN(m.DBPath))
	if err != nil {
		t.Fatalf("open Agent Mail database: %v", err)
	}
	defer db.Close()
	var toldBy sql.NullString
	err = db.QueryRow(`SELECT n.told_by FROM message_notices n JOIN agents a ON a.id = n.agent_id
		WHERE n.message_id = ? AND a.name = ? COLLATE NOCASE`, messageID, agent).Scan(&toldBy)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatalf("read told_by for message %d, %s: %v", messageID, agent, err)
	}
	return toldBy.String
}

// startAgentMail starts Agent Mail's serve-http on a free port with a
// temporary database and storage, waits until it is ready, and stops its
// whole process group when the test ends.
func startAgentMail(t *testing.T) *liveAgentMail {
	t.Helper()
	if testing.Short() {
		t.Skip("live Agent Mail closure skipped under -short")
	}
	repo := liveAgentMailRepo(t)
	python := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(python); err != nil {
		t.Fatalf("Agent Mail python not found at %s (set %s to the checkout): %v", python, liveAgentMailRepoEnv, err)
	}

	tmp := t.TempDir()
	port := freeLocalPort(t)
	token := randomHexToken(t)
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	logPath := filepath.Join(tmp, "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create server log: %v", err)
	}

	cmd := exec.Command(python, "-m", "mcp_agent_mail.cli", "serve-http", "--host", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd.Dir = repo
	// Variables in the process environment win over the checkout's .env
	// (python-decouple reads os.environ first), so the real .env is never used
	// for these settings and is never written.
	cmd.Env = append(os.Environ(),
		"DATABASE_URL=sqlite+aiosqlite:///"+filepath.Join(tmp, "db.sqlite3"),
		"STORAGE_ROOT="+filepath.Join(tmp, "storage"),
		"HTTP_PATH=/mcp/",
		"HTTP_BEARER_TOKEN="+token,
		"HTTP_ALLOW_LOCALHOST_UNAUTHENTICATED=false",
		// Without JWT every caller gets RBAC's default role, "reader", which
		// may not call write tools; the bearer token is still required.
		"HTTP_RBAC_ENABLED=false",
		"MAIL_REMINDERS_ENABLED=true",
		"IDLE_PUSH_ENABLED=false",
	)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		logFile.Close()
		t.Fatalf("start Agent Mail: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
		logFile.Close()
	})

	live := &liveAgentMail{
		BaseURL: base,
		MCPURL:  base + "/mcp/",
		Token:   token,
		LogPath: logPath,
		DBPath:  filepath.Join(tmp, "db.sqlite3"),
		Repo:    repo,
	}
	live.waitReady(t, exited)
	t.Logf("Agent Mail ready at %s after %s (log %s)", base, time.Since(started).Round(time.Millisecond), logPath)
	live.client = agentmail.NewClient(agentmail.WithBaseURL(live.MCPURL), agentmail.WithToken(token), agentmail.WithTimeout(liveAgentMailCallTimeout))
	return live
}

// waitReady polls /health/readiness until it answers 200, failing with the
// log tail when the server exits or the wait runs out.
func (m *liveAgentMail) waitReady(t *testing.T, exited <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(liveAgentMailReadyTimeout)
	httpClient := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			t.Fatalf("Agent Mail exited before it was ready\n%s", m.logTail())
		default:
		}
		resp, err := httpClient.Get(m.BaseURL + "/health/readiness")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("Agent Mail not ready after %s\n%s", liveAgentMailReadyTimeout, m.logTail())
}

// logTail is the end of the server log, for failure messages.
func (m *liveAgentMail) logTail() string {
	data, err := os.ReadFile(m.LogPath)
	if err != nil {
		return "(no server log: " + err.Error() + ")"
	}
	if len(data) > liveAgentMailLogTailBytes {
		data = data[len(data)-liveAgentMailLogTailBytes:]
	}
	return "server log tail:\n" + string(data)
}

// ctx is a per-call context bounded by liveAgentMailCallTimeout.
func (m *liveAgentMail) ctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), liveAgentMailCallTimeout)
	t.Cleanup(cancel)
	return ctx
}

// ensureProject creates the project for a folder over MCP.
func (m *liveAgentMail) ensureProject(t *testing.T, project string) {
	t.Helper()
	if _, err := m.client.EnsureProject(m.ctx(t), project); err != nil {
		t.Fatalf("ensure project %s: %v\n%s", project, err, m.logTail())
	}
}

// registerAgent registers a named agent in the project over MCP. The client
// remembers its registration token for later sends.
func (m *liveAgentMail) registerAgent(t *testing.T, project, name string) {
	t.Helper()
	opts := agentmail.RegisterAgentOptions{ProjectKey: project, Program: "claude-code", Model: "test", Name: name}
	if _, err := m.client.RegisterAgent(m.ctx(t), opts); err != nil {
		t.Fatalf("register agent %s: %v\n%s", name, err, m.logTail())
	}
}

// sendMessage sends one message from one agent to another over MCP and
// returns its id.
func (m *liveAgentMail) sendMessage(t *testing.T, project, from, to, subject string) int64 {
	t.Helper()
	opts := agentmail.SendMessageOptions{ProjectKey: project, SenderName: from, To: []string{to}, Subject: subject, BodyMD: subject}
	result, err := m.client.SendMessage(m.ctx(t), opts)
	if err != nil {
		t.Fatalf("send message %s -> %s: %v\n%s", from, to, err, m.logTail())
	}
	for _, delivery := range result.Deliveries {
		if delivery.Payload != nil && delivery.Payload.ID > 0 {
			return int64(delivery.Payload.ID)
		}
	}
	t.Fatalf("send message %s -> %s: no message id in %+v", from, to, result)
	return 0
}

// turnEnd asks Agent Mail's turn-end check what agent should be told, with
// the bearer header, and returns the decoded answer.
func (m *liveAgentMail) turnEnd(t *testing.T, project, agent string) map[string]any {
	t.Helper()
	body, err := json.Marshal(map[string]any{"project_key": project, "tool": "claude", "fallback_agent_name": agent})
	if err != nil {
		t.Fatalf("encode turn-end request: %v", err)
	}
	req, err := http.NewRequestWithContext(m.ctx(t), http.MethodPost, m.BaseURL+"/reminders/turn-end", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build turn-end request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("turn-end check: %v\n%s", err, m.logTail())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("turn-end check: HTTP %d: %s", resp.StatusCode, raw)
	}
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatalf("decode turn-end answer %q: %v", raw, err)
	}
	return answer
}

// useLiveAgentMail points the environment's helpers at the live server.
func (e *closureEnv) useLiveAgentMail(m *liveAgentMail) {
	e.set("AGENT_MAIL_URL", m.MCPURL)
	e.set("AGENT_MAIL_TOKEN", m.Token)
}

// insertToldRow writes one row into the helpers' state.db told_records table
// by SQL, the table ntm used before Agent Mail kept told records. The
// state.db is migrated through 018 only, as an ntm from before Loop 8 left
// it, so the table is still there.
func (e *closureEnv) insertToldRow(t *testing.T, project, agent string, messageID int64, toldBy string, toldAt time.Time) {
	t.Helper()
	store, err := state.Open(e.stateDB())
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	defer store.Close()
	if err := store.MigrateThrough(18); err != nil {
		t.Fatalf("migrate state.db through 018: %v", err)
	}
	if _, err := store.DB().Exec(
		`INSERT INTO told_records (project_key, agent_name, message_id, told_by, told_at) VALUES (?, ?, ?, ?, ?)`,
		project, agent, messageID, toldBy, toldAt.UTC().Format(time.RFC3339),
	); err != nil {
		t.Fatalf("insert told record %d: %v", messageID, err)
	}
}

func randomHexToken(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("make bearer token: %v", err)
	}
	return hex.EncodeToString(buf)
}

// Loop 8, Behaviors 8 and 16: an ntm state.db from before Loop 8 (migrated
// through 018, one told record for message M) is opened by the ntm binary
// running agent-hook import-told. Opening the store imports the told record
// into Agent Mail before migration 019 drops told_records, so the command
// itself finds nothing left to send. Agent Mail then holds the claim as
// ntm_stop_hook, and its turn-end check has nothing new for that agent.
func TestClosure_ImportToldAgentMailLive(t *testing.T) {
	mail := startAgentMail(t)
	project := t.TempDir()
	mail.ensureProject(t, project)
	mail.registerAgent(t, project, "RedStone")
	mail.registerAgent(t, project, "BlueLake")
	messageID := mail.sendMessage(t, project, "RedStone", "BlueLake", "already told by ntm")

	env := newClosureEnv(t)
	env.insertToldRow(t, project, "BlueLake", messageID, "stop_hook", time.Now())
	env.useLiveAgentMail(mail)

	first := env.runHelper("execute", "", "agent-hook", "import-told")
	if first.err != nil || strings.TrimSpace(first.stdout) != "Imported 0, skipped 0, failed 0." {
		t.Fatalf("first import: exit %d, err %v\nstdout: %s\nstderr: %s", first.code, first.err, first.stdout, first.stderr)
	}
	t.Logf("first import: %s", strings.TrimSpace(first.stdout))
	if got := mail.storedToldBy(t, messageID, "BlueLake"); got != "ntm_stop_hook" {
		t.Fatalf("stored told_by = %q, want ntm_stop_hook (ntm's stop_hook, mapped, imported when the store opened)", got)
	}
	assertNoToldRecordsTable(t, env.stateDB())

	if answer := mail.turnEnd(t, project, "BlueLake"); answer["status"] != "nothing_new" {
		t.Fatalf("turn-end for BlueLake = %v, want status nothing_new", answer)
	}

	second := env.runHelper("execute", "", "agent-hook", "import-told")
	if second.err != nil || strings.TrimSpace(second.stdout) != "Imported 0, skipped 0, failed 0." {
		t.Fatalf("second import: exit %d, err %v\nstdout: %s\nstderr: %s", second.code, second.err, second.stdout, second.stderr)
	}
	t.Logf("second import: %s", strings.TrimSpace(second.stdout))
}

// untoldIDs lists the ids fetch_inbox untold_only=true returns for agent: the
// messages no hook or nudge has told it about yet. It is a raw MCP call
// because ntm's FetchInbox has no untold_only option. The server's
// fetch_inbox takes no registration_token, so none is sent.
func (m *liveAgentMail) untoldIDs(t *testing.T, project, agent string) []int64 {
	t.Helper()
	args := map[string]any{"project_key": project, "agent_name": agent, "untold_only": true, "limit": 50}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "fetch_inbox", "arguments": args},
	})
	if err != nil {
		t.Fatalf("encode fetch_inbox call: %v", err)
	}
	req, err := http.NewRequestWithContext(m.ctx(t), http.MethodPost, m.MCPURL, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build fetch_inbox call: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+m.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("fetch_inbox untold_only: %v\n%s", err, m.logTail())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fetch_inbox untold_only: HTTP %d: %s", resp.StatusCode, raw)
	}
	type item struct {
		ID int64 `json:"id"`
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent *struct {
				Result []item `json:"result"`
			} `json:"structuredContent"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		t.Fatalf("decode fetch_inbox answer %q: %v", raw, err)
	}
	if len(rpc.Error) > 0 || rpc.Result.IsError {
		t.Fatalf("fetch_inbox untold_only failed: %s", raw)
	}
	if len(rpc.Result.Content) == 0 {
		// An empty list comes back with no text content, only structured.
		if rpc.Result.StructuredContent == nil {
			t.Fatalf("fetch_inbox untold_only answered no content: %s", raw)
		}
		ids := make([]int64, 0, len(rpc.Result.StructuredContent.Result))
		for _, it := range rpc.Result.StructuredContent.Result {
			ids = append(ids, it.ID)
		}
		return ids
	}
	text := []byte(rpc.Result.Content[0].Text)
	var items []item
	if err := json.Unmarshal(text, &items); err != nil {
		var wrapped struct {
			Result []item `json:"result"`
		}
		if err := json.Unmarshal(text, &wrapped); err != nil {
			t.Fatalf("decode fetch_inbox messages %q: %v", text, err)
		}
		items = wrapped.Result
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

// registrationToken is the token Agent Mail issued when agent registered.
func (m *liveAgentMail) registrationToken(t *testing.T, project, agent string) string {
	t.Helper()
	token := m.client.RegistrationToken(project, agent)
	if token == "" {
		t.Fatalf("no registration token kept for %s in %s", agent, project)
	}
	return token
}

// runAgentMailHook runs Agent Mail's own Stop hook, am-hook from the
// checkout's virtualenv, in dir with Claude's stdin, as agent. Its log goes
// under the environment's HOME. It returns the hook's stdout.
func (e *closureEnv) runAgentMailHook(t *testing.T, m *liveAgentMail, dir, agent, stdin string) string {
	t.Helper()
	hook := filepath.Join(m.Repo, ".venv", "bin", "am-hook")
	if _, err := os.Stat(hook); err != nil {
		t.Fatalf("Agent Mail hook not found at %s: %v", hook, err)
	}
	cmd := exec.Command(hook, "stop", "--tool", "claude", "--project", dir)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"HOME="+e.vars["HOME"],
		"AGENT_MAIL_URL="+m.BaseURL,
		"AGENT_MAIL_TOKEN="+m.Token,
		"AGENT_NAME="+agent,
		"MCP_AGENT_MAIL_AGENT_NAME=",
		"MCP_AGENT_MAIL_WINDOW_ID=",
	)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("am-hook stop: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// hookAnnounced reports whether a Stop hook's stdout is a block decision whose
// reason names subject. Empty stdout is false; anything else fails the test.
func hookAnnounced(t *testing.T, name, out, subject string) bool {
	t.Helper()
	if strings.TrimSpace(out) == "" {
		return false
	}
	decision := parseStopDecision(t, out)
	if decision.Decision != "block" || !strings.Contains(decision.Reason, subject) {
		t.Fatalf("%s printed %q, want a block decision naming %q or nothing", name, out, subject)
	}
	return true
}

// Loop 8, Behavior 17: with ntm's Stop hook and Agent Mail's own Stop hook in
// one repo, the agent is told about a message once in total, in either order,
// and Agent Mail records which hook told it.
func TestClosure_BothStopHooksTellOnceAgentMailLive(t *testing.T) {
	mail := startAgentMail(t)

	cases := []struct {
		name       string
		ntmFirst   bool
		wantToldBy string
	}{
		{name: "ntm first", ntmFirst: true, wantToldBy: "ntm_stop_hook"},
		{name: "agent mail first", ntmFirst: false, wantToldBy: "turn_end_hook"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newClosureEnv(t)
			project := env.workDir
			mail.ensureProject(t, project)
			mail.registerAgent(t, project, "RedStone")
			mail.registerAgent(t, project, "BlueLake")
			subject := "stop hooks closure: " + tc.name
			messageID := mail.sendMessage(t, project, "RedStone", "BlueLake", subject)

			env.useLiveAgentMail(mail)
			env.set("AGENT_NAME", "BlueLake")
			env.seedRegistry(t, "stoplive", "BlueLake", mail.registrationToken(t, project, "BlueLake"))

			stdinBytes, err := json.Marshal(map[string]any{"session_id": "s1", "cwd": project, "stop_hook_active": false})
			if err != nil {
				t.Fatalf("encode stop input: %v", err)
			}
			stdin := string(stdinBytes)
			runNtm := func() string {
				run := env.runHelper("execute", stdin, "agent-hook", "stop", "--project", project)
				if run.err != nil {
					t.Fatalf("ntm agent-hook stop: %v\nstdout: %s", run.err, run.stdout)
				}
				return run.stdout
			}
			runAgentMail := func() string { return env.runAgentMailHook(t, mail, project, "BlueLake", stdin) }

			var ntmOut, amOut string
			if tc.ntmFirst {
				ntmOut = runNtm()
				amOut = runAgentMail()
			} else {
				amOut = runAgentMail()
				ntmOut = runNtm()
			}
			ntmTold := hookAnnounced(t, "ntm agent-hook stop", ntmOut, subject)
			amTold := hookAnnounced(t, "am-hook stop", amOut, subject)
			t.Logf("ntm hook announced: %v; am-hook announced: %v", ntmTold, amTold)
			if ntmTold == amTold {
				t.Fatalf("want exactly one hook to announce %q; ntm announced %v, am-hook announced %v\nntm stdout: %q\nam-hook stdout: %q",
					subject, ntmTold, amTold, ntmOut, amOut)
			}
			if first := ntmTold == tc.ntmFirst; !first {
				t.Fatalf("the hook that ran second announced (ntm first = %v, ntm announced = %v)", tc.ntmFirst, ntmTold)
			}
			if got := mail.storedToldBy(t, messageID, "BlueLake"); got != tc.wantToldBy {
				t.Fatalf("stored told_by = %q, want %q", got, tc.wantToldBy)
			}
		})
	}
}

// useInProcessLiveAgentMail points this test process at the live server, with
// its own config, data and home folders, so ntm code run in-process (the idle
// nudger) reaches Agent Mail and keeps its state in temporary folders.
func useInProcessLiveAgentMail(t *testing.T, m *liveAgentMail) {
	t.Helper()
	useInProcessAgentMail(t, m.MCPURL, m.Token)
}

// useInProcessAgentMail points this test process at the Agent Mail MCP url
// (with a bearer token, if any), with its own config, data and home folders.
func useInProcessAgentMail(t *testing.T, mcpURL, token string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("AGENT_MAIL_URL", mcpURL)
	t.Setenv("AGENT_MAIL_TOKEN", token)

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

// Loop 8, Behavior 18: the idle nudge claims through Agent Mail. A send that
// fails leaves the message untold there; the next poll types the reminder once,
// Agent Mail records ntm_idle_nudge, and its turn-end check then has nothing
// new. Only the pane side (targets, pane state, typing) is faked; the nudger's
// Agent Mail wiring is production's, pointed at the live server.
func TestClosure_IdleNudgeClaimsAndReleasesAgentMailLive(t *testing.T) {
	mail := startAgentMail(t)
	useInProcessLiveAgentMail(t, mail)

	project := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatalf("create project folder: %v", err)
	}
	mail.ensureProject(t, project)
	mail.registerAgent(t, project, "RedStone")
	mail.registerAgent(t, project, "BlueLake")

	const session = "nudgelive"
	registry := agentmail.NewSessionAgentRegistry(session, project)
	registry.AddAgent(session+"__cc_1", "%1", "BlueLake")
	registry.SetRegistrationToken("BlueLake", mail.registrationToken(t, project, "BlueLake"))
	if err := agentmail.SaveSessionAgentRegistry(registry); err != nil {
		t.Fatalf("save session registry: %v", err)
	}

	subject := "idle nudge closure check"
	messageID := mail.sendMessage(t, project, "RedStone", "BlueLake", subject)

	target := nudgeTarget{PaneID: "%1", AgentType: tmux.AgentClaude, Agent: "BlueLake"}
	var sent []string
	var sendErr error
	deps := productionIdleNudgeDeps(session, &resilience.SpawnManifest{Session: session, ProjectDir: project})
	deps.Targets = func(context.Context) ([]nudgeTarget, error) { return []nudgeTarget{target}, nil }
	deps.PaneState = func(context.Context, nudgeTarget) (paneNudgeState, error) {
		return paneNudgeState{Live: true, Idle: true}, nil
	}
	var recorded []string
	deps.Record = func(agent string, msg agentmail.InboxMessage) {
		recorded = append(recorded, fmt.Sprintf("%s %d %s: %s", agent, msg.ID, msg.From, msg.Subject))
	}
	deps.Send = func(_ nudgeTarget, text string) error {
		if sendErr != nil {
			return sendErr
		}
		sent = append(sent, text)
		return nil
	}
	nudger := newIdleNudger(deps)

	// Poll 1: typing fails, so the claim must be released in Agent Mail.
	sendErr = errors.New("tmux send failed (test)")
	nudger.poll(context.Background())
	if len(sent) != 0 {
		t.Fatalf("a failing sender recorded %d sends", len(sent))
	}
	if untold := mail.untoldIDs(t, project, "BlueLake"); !slices.Contains(untold, messageID) {
		t.Fatalf("after the failed send, fetch_inbox untold_only = %v, want it to still list message %d (claim not released)", untold, messageID)
	}

	// Poll 2: typing works, so the reminder goes out once.
	sendErr = nil
	nudger.poll(context.Background())
	if len(sent) != 1 || !strings.Contains(sent[0], subject) {
		t.Fatalf("after the working poll, sent = %q, want one reminder naming %q", sent, subject)
	}
	if got := mail.storedToldBy(t, messageID, "BlueLake"); got != "ntm_idle_nudge" {
		t.Fatalf("stored told_by = %q, want ntm_idle_nudge (the nudge claims through Agent Mail)", got)
	}
	// Each poll that claimed recorded a feed event with Agent Mail's sender
	// and subject: the failed one (before its release) and the working one.
	wantRecord := fmt.Sprintf("BlueLake %d RedStone: %s", messageID, subject)
	if len(recorded) != 2 || recorded[0] != wantRecord || recorded[1] != wantRecord {
		t.Fatalf("feed records = %q, want %q twice", recorded, wantRecord)
	}
	if answer := mail.turnEnd(t, project, "BlueLake"); answer["status"] != "nothing_new" {
		t.Fatalf("turn-end for BlueLake = %v, want status nothing_new", answer)
	}

	// Poll 3: nothing new, nothing typed.
	nudger.poll(context.Background())
	if len(sent) != 1 {
		t.Fatalf("a later poll typed again: %q", sent)
	}
}

// inbox fetches agent's messages through ntm's own client, as the idle nudge
// does, with announceable_only when asked.
func (m *liveAgentMail) inbox(t *testing.T, project, agent string, announceableOnly bool) []agentmail.InboxMessage {
	t.Helper()
	msgs, err := m.client.FetchInbox(m.ctx(t), agentmail.FetchInboxOptions{
		ProjectKey: project, AgentName: agent, Limit: 50, AnnounceableOnly: announceableOnly,
	})
	if err != nil {
		t.Fatalf("fetch_inbox for %s (announceable_only %v): %v\n%s", agent, announceableOnly, err, m.logTail())
	}
	return msgs
}

// inboxMessage is message id in msgs, or nil.
func inboxMessage(msgs []agentmail.InboxMessage, id int64) *agentmail.InboxMessage {
	for i := range msgs {
		if int64(msgs[i].ID) == id {
			return &msgs[i]
		}
	}
	return nil
}

// liveSnoozeLead is how far ahead the closure snoozes: long enough for the
// "silent before" checks (two hooks, a refused snooze, two fetches) to finish
// before it ends.
const liveSnoozeLead = 5 * time.Second

// Loop 8, Behaviors 21, 23 and 24: a message Agent Mail's am-hook told once is
// snoozed through the ntm binary. Agent Mail shows the snooze in fetch_inbox;
// a refused snooze (a past time) prints Agent Mail's reason, exits 1 and
// changes nothing; both Stop hooks are silent and announceable_only (the idle
// nudge's check) lists nothing until the time. After it, announceable_only
// lists the message, the first hook to run announces it, and the other is
// silent.
func TestClosure_SnoozeHonoredByBothHooksAgentMailLive(t *testing.T) {
	mail := startAgentMail(t)
	env := newClosureEnv(t)
	project := env.workDir
	mail.ensureProject(t, project)
	mail.registerAgent(t, project, "RedStone")
	mail.registerAgent(t, project, "BlueLake")
	subject := "snooze closure check"
	messageID := mail.sendMessage(t, project, "RedStone", "BlueLake", subject)

	env.useLiveAgentMail(mail)
	env.set("AGENT_NAME", "BlueLake")
	env.seedRegistry(t, "snoozelive", "BlueLake", mail.registrationToken(t, project, "BlueLake"))
	stdinBytes, err := json.Marshal(map[string]any{"session_id": "s1", "cwd": project, "stop_hook_active": false})
	if err != nil {
		t.Fatalf("encode stop input: %v", err)
	}
	stdin := string(stdinBytes)
	runNtm := func() string {
		run := env.runHelper("execute", stdin, "agent-hook", "stop", "--project", project)
		if run.err != nil {
			t.Fatalf("ntm agent-hook stop: %v\nstdout: %s", run.err, run.stdout)
		}
		return run.stdout
	}
	runAgentMail := func() string { return env.runAgentMailHook(t, mail, project, "BlueLake", stdin) }

	// Told once, by Agent Mail's own hook.
	if !hookAnnounced(t, "am-hook stop", runAgentMail(), subject) {
		t.Fatal("am-hook didn't tell the new message")
	}

	until := time.Now().UTC().Add(liveSnoozeLead).Truncate(time.Second)
	run := env.snoozeAs("BlueLake", strconv.FormatInt(messageID, 10), "--until", until.Format(time.RFC3339), "--project", project)
	if run.err != nil {
		t.Fatalf("ntm mail snooze: code %d\nstdout: %s\nstderr: %s\n%s", run.code, run.stdout, run.stderr, mail.logTail())
	}
	if want := "Snoozed message " + strconv.FormatInt(messageID, 10) + " until " + until.Format(time.RFC3339); !strings.HasPrefix(run.stdout, want) {
		t.Fatalf("snooze stdout = %q, want it to start %q", run.stdout, want)
	}
	shown := inboxMessage(mail.inbox(t, project, "BlueLake", false), messageID)
	if shown == nil || shown.SnoozedUntil == nil || !shown.SnoozedUntil.Equal(until) {
		t.Fatalf("fetch_inbox shows message %d as %+v, want snoozed_until %s", messageID, shown, until.Format(time.RFC3339))
	}

	// Behavior 21: Agent Mail refuses a past time, and the snooze stands.
	refused := env.snoozeAs("BlueLake", strconv.FormatInt(messageID, 10), "--until", "2020-01-01T00:00:00Z", "--project", project)
	if refused.code != 1 || !strings.Contains(refused.stderr, "until must be a future ISO-8601 time") {
		t.Fatalf("past-time snooze: code %d, stderr %q; want exit 1 with Agent Mail's reason", refused.code, refused.stderr)
	}
	if again := inboxMessage(mail.inbox(t, project, "BlueLake", false), messageID); again == nil || again.SnoozedUntil == nil || !again.SnoozedUntil.Equal(until) {
		t.Fatalf("after the refused snooze fetch_inbox shows %+v, want snoozed_until still %s", again, until.Format(time.RFC3339))
	}

	ntmBefore, amBefore := runNtm(), runAgentMail()
	announceableBefore := mail.inbox(t, project, "BlueLake", true)
	if time.Now().After(until) {
		t.Fatalf("the checks before the snooze ended took past %s; raise liveSnoozeLead", until.Format(time.RFC3339))
	}
	if hookAnnounced(t, "ntm agent-hook stop", ntmBefore, subject) || hookAnnounced(t, "am-hook stop", amBefore, subject) {
		t.Fatalf("a hook told the snoozed message before its time: ntm %q, am-hook %q", ntmBefore, amBefore)
	}
	if inboxMessage(announceableBefore, messageID) != nil {
		t.Fatalf("announceable_only listed the snoozed message before its time: %+v", announceableBefore)
	}

	// Behavior 24: once the time passes, the nudge's check lists the return.
	deadline := time.Now().Add(10 * time.Second)
	for inboxMessage(mail.inbox(t, project, "BlueLake", true), messageID) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("announceable_only never listed message %d after its snooze ended at %s", messageID, until.Format(time.RFC3339))
		}
		time.Sleep(250 * time.Millisecond)
	}

	ntmAfter := runNtm()
	amAfter := runAgentMail()
	if !hookAnnounced(t, "ntm agent-hook stop", ntmAfter, subject) {
		t.Fatalf("ntm's hook, first after the snooze ended, didn't announce it: %q", ntmAfter)
	}
	if hookAnnounced(t, "am-hook stop", amAfter, subject) {
		t.Fatalf("am-hook announced the returned message again: %q", amAfter)
	}
	if got := mail.storedToldBy(t, messageID, "BlueLake"); got != agentmail.ToldByNtmStopHook {
		t.Fatalf("stored told_by = %q, want ntm_stop_hook (the return was told by ntm's hook)", got)
	}
	if left := mail.inbox(t, project, "BlueLake", true); inboxMessage(left, messageID) != nil {
		t.Fatalf("announceable_only still lists message %d after its return was told", messageID)
	}
}
