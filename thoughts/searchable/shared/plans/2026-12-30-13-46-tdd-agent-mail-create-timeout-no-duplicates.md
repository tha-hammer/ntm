# bd-019oo: slow Agent Mail saves and duplicate identities, TDD plan

## Overview

Two small changes:

1. Give one `create_agent_identity` call 9s instead of 3s.
2. When a create times out, do not create again for that pane in the same process.

This stops duplicates caused by timeouts only. A busy answer, a dropped connection, or a server error raised after the identity row was saved can still produce a second identity (see Known gaps).

Review applied: `thoughts/searchable/shared/plans/2026-12-30-13-46-tdd-agent-mail-create-timeout-no-duplicates-REVIEW.md`.

**What has been run** (on a scratch copy): only Behavior 1's red step. Behavior 1's green step and all of Behavior 2 have not been compiled or run; check them as you go.

Research: `thoughts/searchable/shared/research/2026-12-30-13-46-agent-mail-create-identity-timeout-duplicates.md`

## Current State Analysis

- `internal/agentmail/tools.go:122` allows 3s. Observed saves took about 2-5.5s.
- `spawn` registers each pane before launch (`internal/cli/spawn.go:2259`) and again afterwards (`:2783` JSON; `:2869` and `:2925` non-JSON). Each later pass creates again for any pane not in the registry. This made GrayEagle, MagentaGate and SapphireWaterfall.
- The HTTP client times out at 10s (`client.go:27`); only a context that expires first yields `ErrTimeout`.

## Desired End State

- Given a server that takes 5.5s to save, when spawn registers a pane, then the call succeeds and returns the name and token.
- Given a create that times out, when the later passes run, then no second create is sent for that pane and it is reported failed.
- Given a create that returns any other error, when a later pass runs, then it tries again (unchanged). This does not prove the server saved nothing: it inserts the row before committing the archive (`app.py:5478-5491`).

## What We're NOT Doing

- No reconcile after a timeout. The token cannot be looked up, and matching by program and model can claim another agent. Exact matching would need a marker in `task_description`, a list call and a `register_agent` call that rotates the token and is as slow as the create. Waiting longer is smaller and safer.
- Not changing the existing busy reconcile, the busy retries, `register_agent`/`ensure_project` limits, or the server.
- Not removing the duplicate non-JSON pass at `spawn.go:2912-2926`; with change 2 it only reuses or skips.
- No change to `internal/robot/spawn.go`: it makes one attempt per pane and picks up the longer limit from `tools.go`.

## Decisions (made unattended, per the brief)

- **9s**: about 1.6 times the slowest observed save, and 1s under the HTTP client's 10s.
- **Package-level `sync.Map`** rather than a map passed through five call sites: a caller cannot forget to share it, and the tests exercise the same wiring as production. Keyed by project dir and pane ID. Entries last for the process, which for `ntm spawn` is one spawn.
- **Trade-off**: today the second pass often gives a timed-out pane a (second) identity, written to its per-pane identity file. After this change such a pane has no identity until it registers itself or is re-added. This is accepted: the brief requires no duplicates, and at 9s it should be rare.
- Step 4.5 of the plan command (create/update a bd issue) and `silmari-oracle sync` were skipped: bd-019oo exists, and this run writes documents only.

## Testing Strategy

Go `testing` with `httptest`. No live Agent Mail server, no real sleeps beyond 100ms.

Run every command through this wrapper so `cass` and `cm` are off PATH, tmux is private (`internal/cli`'s `TestMain` kills test sessions on the tmux server it finds) and no test can reach the live server. Save it in a scratch folder as `gt.sh`:

```sh
#!/bin/sh
# usage: sh gt.sh <go test arguments>, from /home/maceo/Dev/ntm
S=/mnt/agent-tmp/claude-1000/s/516585969124/scratchpad/mail-plan
mkdir -p "$S/tmux"
export PATH=/usr/local/go/bin:/usr/bin:/bin TMUX_TMPDIR="$S/tmux" AGENT_MAIL_URL=http://127.0.0.1:1/mcp/
unset TMUX TMUX_PANE AGENT_MAIL_TOKEN
exec go test "$@"
```

## Workflow Closure

`ntm spawn` -> pre-launch pass -> later pass(es) -> `CreateAgentIdentity` -> server

### Closure Test: one spawn creates at most one identity per pane  [BLOCKING: crosses the client/server boundary]
- **SOURCE**: a fake Agent Mail server that never answers the create.
- **TRIGGER**: `resolvePaneAgentMailName` then `registerSpawnedAgents` twice, the functions and order `spawnSessionLogic` uses.
- **DRIVERS**: none; all synchronous.
- **OBSERVE**: create requests received by the server, and the returned status.
- **FORBIDDEN SPAN**: the set of timed-out panes is never read or written by the test.
- **RED-AT-SEAM**: without change 2 the server receives 5 creates, not 2.
- **DRIVABILITY**: server URL from `cfg`; `agentmail.CreateIdentityTimeout` shortens the wait.
- **EXECUTION**: `httptest` only; never skipped.

`spawnSessionLogic` itself is not driven: it needs a tmux session, and the change adds no wiring there.

## Behavior 1: one create may take as long as a slow save

**Property**: none, fixed input (a single constant limit).

**Files**: `internal/agentmail/tools.go`, `internal/agentmail/tools_httptest_test.go`

### Red

In `internal/agentmail/tools_httptest_test.go`, add `"io"` to the imports and append:

```go
// TestCreateAgentIdentityAllowsASlowSave pins the time one create call may
// take. The server took up to about 5.5s to save an identity on 2026-12-30.
// The limit must also end before the HTTP client's own timeout, so that a slow
// server is reported as ErrTimeout rather than ErrServerUnavailable.
func TestCreateAgentIdentityAllowsASlowSave(t *testing.T) {
	t.Parallel()

	var budget time.Duration
	transport := deadlineRecorder(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok {
			t.Error("create request has no deadline")
		}
		budget = time.Until(deadline)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"id":7,"name":"BlueLake"}}`)),
		}, nil
	})

	c := NewClient(WithHTTPClient(&http.Client{Transport: transport, Timeout: DefaultTimeout}))
	if _, err := c.CreateAgentIdentity(context.Background(), RegisterAgentOptions{
		ProjectKey: "/test",
		Program:    "claude-code",
		Model:      "opus",
	}); err != nil {
		t.Fatalf("CreateAgentIdentity: %v", err)
	}
	if budget < 8*time.Second || budget > DefaultTimeout-500*time.Millisecond {
		t.Fatalf("create request budget = %v, want between 8s and %v", budget, DefaultTimeout-500*time.Millisecond)
	}
}

type deadlineRecorder func(*http.Request) (*http.Response, error)

func (f deadlineRecorder) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
```

```sh
sh gt.sh ./internal/agentmail -run 'TestCreateAgentIdentityAllowsASlowSave' -count=1
```
Expected (run on a scratch copy): `create request budget = 2.999854138s, want between 8s and 9.5s`.

### Green

`internal/agentmail/tools.go`, before line 108, insert:

```go
// CreateIdentityTimeout is the time one create_agent_identity call may take.
// The server commits the identity to its archive before it answers, which took
// up to about 5.5s on 2026-12-30. Keep it under DefaultTimeout so that a slow
// server is reported as ErrTimeout. Tests shorten it.
var CreateIdentityTimeout = 9 * time.Second

```

Line 122:

```go
// before
result, err := c.callToolWithBusyRetry(ctx, "create_agent_identity", args, 3*time.Second, 3)
// after
result, err := c.callToolWithBusyRetry(ctx, "create_agent_identity", args, CreateIdentityTimeout, 3)
```

```sh
sh gt.sh ./internal/agentmail -run 'TestCreateAgentIdentity' -count=1
```

## Behavior 2: a timed-out create is not sent again

**Outcome unknown** means `agentmail.IsTimeout(err)` or `context.DeadlineExceeded`. `IsTimeout` also covers a server JSON-RPC message that says "timeout" or "timed out" (`errors.go`), where not retrying is equally right.

**Edge cases**: a create answered with another error is retried; a second pane still gets its own attempt; a pane already in the registry is reused before the check; the 15s caller context expiring between busy retries (`context.DeadlineExceeded`) counts as a timeout.

**Property**: none; the inputs are three fixed server outcomes.

**Files**: `internal/cli/spawn.go`, `internal/cli/spawn_test.go`

### Red

In `internal/cli/spawn_test.go`, add `"github.com/Dicklesworthstone/ntm/internal/agentmail"` to the imports and append:

```go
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
```

Do Behavior 1 first (the test uses `CreateIdentityTimeout`).

```sh
sh gt.sh ./internal/cli -run 'TestSpawnDoesNotCreateAgainAfterATimedOutCreate|TestSpawnCreatesAgainAfterARefusedCreate' -count=1
```
Expected: the first fails with `create_agent_identity calls = 5, want one for each pane (2)`; the second passes. Not yet run.

### Green

`internal/cli/spawn.go` (`sync`, `context`, `errors` are already imported).

(a) Before line 3232 (the `registerSpawnedAgents` comment), insert:

```go
// unconfirmedIdentities holds the panes whose create_agent_identity call timed
// out. The server can finish such a call after ntm stops waiting, so a second
// create would leave an orphan identity. spawn registers a pane more than once
// (before launch and again after), which is why this outlives one call.
var unconfirmedIdentities sync.Map // "<project dir>\x00<pane ID>" -> struct{}

```

(b) After the reuse block (before line 3314, `// Map agent type to program name`), insert:

```go
		createKey := workingDir + "\x00" + agent.paneID
		if _, unconfirmed := unconfirmedIdentities.Load(createKey); unconfirmed {
			status.AgentsFailed++
			continue
		}

```

(c) Lines 3360-3366:

```go
// before
			if err != nil {
				status.AgentsFailed++

// after
			if err != nil {
				if agentmail.IsTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
					unconfirmedIdentities.Store(createKey, struct{}{})
				}
				status.AgentsFailed++
```

The existing warning and `continue` stay.

```sh
sh gt.sh ./internal/cli -run 'TestSpawnDoesNotCreateAgainAfterATimedOutCreate|TestSpawnCreatesAgainAfterARefusedCreate' -count=1
```

### Refactor

Nothing further: one declaration, one check, one store.

## Final checks

```sh
cd /home/maceo/Dev/ntm
gofmt -l internal/agentmail internal/cli
go vet ./internal/agentmail ./internal/cli ./internal/robot
go build ./cmd/ntm
sh gt.sh ./internal/agentmail -count=1
sh gt.sh ./internal/cli -run 'Spawn|AgentMail|AgentHook|Add' -count=1
sh gt.sh ./internal/robot -run 'Spawn|AgentMail' -count=1
```
`go build ./cmd/ntm` writes `./ntm` in the repo root; use `-o` with a scratch path if that is unwanted. Do not run `internal/serve`.

## Worst-case spawn delay (N panes, registered one after another)

| Server state | Before | After |
|---|---|---|
| Down (refused) | about 0 | about 0 |
| Hung, nothing answers | health check 2s per pass: 2(N+2)s, plus up to about 3s for the session coordinator | same |
| Healthy checks, create hangs, non-JSON | 3 passes x N x 3s = 9N s (N=4: 36s) | N x 9s = 9N s (N=4: 36s) |
| Healthy checks, create hangs, JSON | 2 passes x N x 3s = 6N s (N=4: 24s) | 9N s (N=4: 36s) |
| `--robot-spawn`, create hangs | 3N s | 9N s (N=4: 36s) |

The 15s caller contexts (`spawn.go:3321`, `robot/spawn.go:913`) leave room for one 9s attempt. With repeated busy answers they still cap a pane at 15s per pass, plus 5s reconcile, as before. `EnsureProject` (3s per call) is unchanged and not counted in the create rows.

## Known gaps (suggested follow-ups, not created)

0. A server error raised after the row is inserted (for example an archive lock error) is an ordinary tool error, so the next pass creates a second identity.
1. Busy answers: the client re-sends the non-idempotent create up to 3 times, and the reconcile matches program and model, so it can claim another agent.
2. A connection dropped after the server received the create is `ErrServerUnavailable` and is retried by the next pass.
3. `register_agent` still has 3s, and it also commits to the archive (session coordinator).
4. Non-JSON spawn runs the after-launch registration twice.
5. Panes whose pre-launch create fails launch without `AGENT_NAME`, even if a later pass names them.
6. mcp_agent_mail: profile saves take seconds.

## References

- `bd show bd-019oo`
- `internal/agentmail/client.go:410-544`, `internal/cli/spawn.go:3219-3411`, `internal/robot/spawn.go:896-965`
