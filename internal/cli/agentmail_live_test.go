package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/sqliteutil"
	"github.com/Dicklesworthstone/ntm/internal/state"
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

	client *agentmail.Client
}

// storedToldBy reads the told_by Agent Mail saved for one message and
// recipient, straight from the server's database (read-only observation).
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
	repo := os.Getenv(liveAgentMailRepoEnv)
	if repo == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("find home folder for the Agent Mail checkout: %v", err)
		}
		repo = filepath.Join(home, "Dev", "mcp_agent_mail")
	}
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
// by SQL, the table ntm used before Agent Mail kept told records.
func (e *closureEnv) insertToldRow(t *testing.T, project, agent string, messageID int64, toldBy string, toldAt time.Time) {
	t.Helper()
	store, err := state.Open(e.stateDB())
	if err != nil {
		t.Fatalf("open state.db: %v", err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatalf("migrate state.db: %v", err)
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

// Loop 8, Behavior 8: after ntm imports what it already told, Agent Mail's
// turn-end check has nothing new for that agent, and a second import skips
// every record.
func TestClosure_ImportToldAgentMailLive(t *testing.T) {
	mail := startAgentMail(t)
	project := t.TempDir()
	mail.ensureProject(t, project)
	mail.registerAgent(t, project, "RedStone")
	mail.registerAgent(t, project, "BlueLake")
	messageID := mail.sendMessage(t, project, "RedStone", "BlueLake", "already told by ntm")

	env := newClosureEnv(t)
	env.insertToldRow(t, project, "BlueLake", messageID, state.ToldByStopHook, time.Now())
	env.useLiveAgentMail(mail)

	first := env.runHelper("execute", "", "agent-hook", "import-told")
	if first.err != nil || !strings.Contains(first.stdout, "Imported 1, skipped 0, failed 0.") {
		t.Fatalf("first import: exit %d, err %v\nstdout: %s\nstderr: %s", first.code, first.err, first.stdout, first.stderr)
	}
	t.Logf("first import: %s", strings.TrimSpace(first.stdout))
	if got := mail.storedToldBy(t, messageID, "BlueLake"); got != "ntm_stop_hook" {
		t.Fatalf("stored told_by = %q, want ntm_stop_hook (ntm's stop_hook, mapped)", got)
	}

	if answer := mail.turnEnd(t, project, "BlueLake"); answer["status"] != "nothing_new" {
		t.Fatalf("turn-end for BlueLake = %v, want status nothing_new", answer)
	}

	second := env.runHelper("execute", "", "agent-hook", "import-told")
	if second.err != nil || !strings.Contains(second.stdout, "Imported 0, skipped 1, failed 0.") {
		t.Fatalf("second import: exit %d, err %v\nstdout: %s\nstderr: %s", second.code, second.err, second.stdout, second.stderr)
	}
	t.Logf("second import: %s", strings.TrimSpace(second.stdout))
}
