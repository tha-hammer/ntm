package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/resilience"
	"github.com/Dicklesworthstone/ntm/internal/robot"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// The idle nudge: a session's monitor types one reminder into an idle agent's
// pane when the agent has mail it hasn't been told about. Agent Mail keeps who
// was told what: the nudge claims through its turn-end check, as the Stop
// hooks do, so each message is told once, by whichever comes first.

const (
	// idleNudgeFetchTimeout bounds one Agent Mail call, so a slow server can't
	// hold up the other agents in the poll.
	idleNudgeFetchTimeout = 10 * time.Second

	// idleNudgeFetchLimit is how many untold messages one poll looks at to
	// learn that an agent has mail.
	idleNudgeFetchLimit = 50
)

// nudgeTarget is one agent pane the poll looks at.
type nudgeTarget struct {
	PaneID    string
	AgentType tmux.AgentType
	Agent     string
	Pane      tmux.Pane // as listed in this poll, for the live-agent check
}

// paneNudgeState is the PaneNudgeState contract: what the poll knows about a
// pane just before typing, plus whether an agent is running there at all.
type paneNudgeState struct {
	Live bool // an agent process, not a bare shell, is in the pane
	Idle bool
	// RecentHumanActivity: a person may be typing in the pane (see
	// recentHumanActivity).
	RecentHumanActivity bool
	// TypedText: whether a person's unsent text is on the agent's input line.
	TypedText agent.TypedText
}

// idleNudgeDeps are the nudge's ways of reaching the outside world.
type idleNudgeDeps struct {
	ProjectKey string
	Targets    func(ctx context.Context) ([]nudgeTarget, error)
	// Fetch lists the agent's messages Agent Mail's turn-end check would
	// announce now (fetch_inbox announceable_only): untold mail inside the age
	// cutoff and snoozes that have ended. It claims nothing.
	Fetch     func(ctx context.Context, agent string) ([]agentmail.InboxMessage, error)
	PaneState func(ctx context.Context, target nudgeTarget) (paneNudgeState, error)
	// TurnEnd asks Agent Mail's turn-end check for the agent's reminder, which
	// claims what it announces as ntm_idle_nudge.
	TurnEnd func(ctx context.Context, target nudgeTarget) (*agentmail.TurnEndCheckResult, error)
	// Release undoes a claim whose reminder didn't reach the agent.
	Release func(ctx context.Context, target nudgeTarget, claim *agentmail.TurnEndCheckResult) error
	Record  func(agent string, msg agentmail.InboxMessage)
	Send    func(target nudgeTarget, text string) error
}

// idleNudger runs the poll and remembers what it has already logged between
// polls, so a state that lasts, such as a pane with no agent or a session with
// no registry yet, is logged once rather than every poll.
type idleNudger struct {
	deps           idleNudgeDeps
	notLive        map[string]bool
	lastTargetsErr string
	// heldBatches is, per pane, the batch key of the messages last held back
	// because a person was typing, so each batch is logged once.
	heldBatches map[string]string
}

func newIdleNudger(deps idleNudgeDeps) *idleNudger {
	return &idleNudger{deps: deps, notLive: map[string]bool{}, heldBatches: map[string]string{}}
}

// idleNudgeTicker makes the loop's ticker: its channel and its stop function.
type idleNudgeTicker func(interval time.Duration) (<-chan time.Time, func())

func timeIdleNudgeTicker(interval time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(interval)
	return ticker.C, ticker.Stop
}

// runIdleNudgeLoop polls on every tick until ctx ends.
func runIdleNudgeLoop(ctx context.Context, interval time.Duration, newTicker idleNudgeTicker, nudger *idleNudger) {
	ticks, stop := newTicker(interval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			nudger.poll(ctx)
		}
	}
}

// poll looks at every agent pane once. A failure for one agent is logged and
// leaves the others to run.
func (n *idleNudger) poll(ctx context.Context) {
	targets, err := n.deps.Targets(ctx)
	if err != nil {
		if err.Error() != n.lastTargetsErr {
			n.lastTargetsErr = err.Error()
			slog.Warn("idle nudge: list agents failed", "error", err)
		}
		return
	}
	n.lastTargetsErr = ""
	for _, target := range targets {
		if ctx.Err() != nil {
			return
		}
		n.nudge(ctx, target)
	}
}

// nudge types one reminder for the mail Agent Mail would announce to target. The order is the scope's:
// learn there is mail (claiming nothing), check the pane, claim through Agent
// Mail's turn-end check, then send, so the busy and live checks are as fresh
// as possible, nothing is claimed while a person types, and a claim another
// hook won types nothing. A send that fails releases the claim, so the next
// poll, or a Stop hook, tells the agent.
func (n *idleNudger) nudge(ctx context.Context, target nudgeTarget) {
	msgs, err := n.deps.Fetch(ctx, target.Agent)
	if err != nil {
		n.warn("fetch inbox", target, err)
		return
	}
	msgs = unreadMessages(msgs)
	if len(msgs) == 0 {
		return
	}

	pane, err := n.deps.PaneState(ctx, target)
	if err != nil {
		n.warn("read pane", target, err)
		return
	}
	if !pane.Live {
		// Reminder text holds other agents' subjects, so it must never reach a
		// shell prompt.
		if !n.notLive[target.PaneID] {
			n.notLive[target.PaneID] = true
			slog.Info("idle nudge: no agent running in pane, not typing", "pane", target.PaneID, "agent", target.Agent)
		}
		return
	}
	delete(n.notLive, target.PaneID)
	if !pane.Idle {
		return // the Stop hook tells a busy agent when its turn ends
	}
	if humanTypingGuardHolds(pane) {
		// Typing into the input line a person is using would garble both. Hold
		// without claiming, so a later poll, or the Stop hook, tells them.
		if batch := messageBatchKey(msgs); n.heldBatches[target.PaneID] != batch {
			n.heldBatches[target.PaneID] = batch
			slog.Info("idle nudge: held, person typing", "pane", target.PaneID, "agent", target.Agent,
				"messages", batch, "recent_keys", pane.RecentHumanActivity, "typed_text", pane.TypedText.String())
		}
		return
	}

	claim, err := n.deps.TurnEnd(ctx, target)
	if err != nil {
		n.warn("turn-end check", target, err)
		return
	}
	if claim.Status != agentmail.TurnEndStatusReminder {
		return // told already (another hook won), or reminders are off
	}
	if claim.Reminder == "" {
		n.release(ctx, target, claim) // nothing to type, so don't keep the claim
		return
	}

	for _, msg := range claim.Messages {
		n.deps.Record(target.Agent, msg.InboxMessage())
	}
	if err := n.deps.Send(target, claim.Reminder); err != nil {
		n.warn("send reminder", target, err)
		n.release(ctx, target, claim) // the next poll tries again
		return
	}
	delete(n.heldBatches, target.PaneID)
	slog.Info("idle nudge: reminder sent", "pane", target.PaneID, "agent", target.Agent, "messages", fmt.Sprint(claim.MessageIDs))
}

// release gives back a claim whose reminder didn't reach the agent, and logs
// a failure: the claim then stays, and the agent is told at no later poll.
func (n *idleNudger) release(ctx context.Context, target nudgeTarget, claim *agentmail.TurnEndCheckResult) {
	if err := n.deps.Release(ctx, target, claim); err != nil {
		n.warn("release claim", target, err)
	}
}

// messageBatchKey names a set of messages by their sorted IDs, so the same
// messages give the same key in any order.
func messageBatchKey(msgs []agentmail.InboxMessage) string {
	ids := make([]int, 0, len(msgs))
	for _, msg := range msgs {
		ids = append(ids, msg.ID)
	}
	slices.Sort(ids)
	return fmt.Sprint(ids)
}

func (n *idleNudger) warn(step string, target nudgeTarget, err error) {
	slog.Warn("idle nudge: "+step+" failed", "pane", target.PaneID, "agent", target.Agent, "error", err)
}

// humanTypingGuardHolds applies the Human Typing Guard: hold while a person's
// keystrokes are recent, or while their unsent text is on the input line,
// however long ago they typed it. Unknown typed text leaves the keystroke
// check to decide alone.
func humanTypingGuardHolds(s paneNudgeState) bool {
	return s.RecentHumanActivity || s.TypedText == agent.TypedTextPresent
}

// recentHumanActivity reports whether a person may be typing in paneID: some
// attached client showing that pane sent keystrokes less than quiet ago. A
// time in the future, from clock skew, counts as recent. When the clients
// couldn't be read, it holds too: the nudge waits for the next poll rather
// than risk typing over a person.
func recentHumanActivity(clients []tmux.ClientActivity, paneID string, now time.Time, quiet time.Duration, readErr error) bool {
	if readErr != nil {
		return true
	}
	return slices.ContainsFunc(clients, func(c tmux.ClientActivity) bool {
		return c.PaneID == paneID && now.Sub(c.Activity) < quiet
	})
}

func unreadMessages(msgs []agentmail.InboxMessage) []agentmail.InboxMessage {
	unread := make([]agentmail.InboxMessage, 0, len(msgs))
	for _, msg := range msgs {
		if msg.ReadAt == nil {
			unread = append(unread, msg)
		}
	}
	return unread
}

// nudgeTool is the coding tool in a pane, as Agent Mail's turn-end check
// names it.
func nudgeTool(agentType tmux.AgentType) string {
	if agentType.Canonical() == tmux.AgentCodex {
		return "codex"
	}
	return "claude"
}

// productionIdleNudgeDeps wires the nudge to the session's panes and agent
// registry, Agent Mail, tmux and ntm's attention feed.
func productionIdleNudgeDeps(session string, manifest *resilience.SpawnManifest) idleNudgeDeps {
	projectKey := manifest.ProjectDir
	typingQuiet := manifest.HumanTypingQuiet()
	return idleNudgeDeps{
		ProjectKey: projectKey,
		Targets: func(ctx context.Context) ([]nudgeTarget, error) {
			panes, err := tmux.GetPanesContext(ctx, session)
			if err != nil {
				return nil, fmt.Errorf("list panes: %w", err)
			}
			// Read on every poll, so agents added while the monitor runs are found.
			registry, err := agentmail.LoadBestSessionAgentRegistry(session, projectKey)
			if err != nil {
				return nil, fmt.Errorf("load agent registry: %w", err)
			}
			if registry == nil {
				return nil, errNoAgentRegistry
			}
			return nudgeTargets(registry, panes), nil
		},
		Fetch: func(ctx context.Context, agent string) ([]agentmail.InboxMessage, error) {
			ctx, cancel := context.WithTimeout(ctx, idleNudgeFetchTimeout)
			defer cancel()
			return newAgentMailClient(projectKey).FetchInbox(ctx, agentmail.FetchInboxOptions{
				ProjectKey:       projectKey,
				AgentName:        agent,
				Limit:            idleNudgeFetchLimit,
				AnnounceableOnly: true,
			})
		},
		PaneState: func(ctx context.Context, target nudgeTarget) (paneNudgeState, error) {
			screen, err := tmux.CaptureForStatusDetectionContext(ctx, target.PaneID)
			if err != nil {
				return paneNudgeState{}, err
			}
			// Styled, to tell a person's typed text from preview text.
			styled, err := tmux.CapturePaneOutputANSIContext(ctx, target.PaneID, tmux.LinesStatusDetection)
			if err != nil {
				return paneNudgeState{}, err
			}
			clients, clientsErr := tmux.ListClientActivityContext(ctx)
			if clientsErr != nil {
				slog.Warn("idle nudge: list tmux clients failed, holding", "pane", target.PaneID, "agent", target.Agent, "error", clientsErr)
			}
			return paneNudgeState{
				Live:                tmux.PaneAgentProcess(target.Pane).Canonical() == target.AgentType.Canonical(),
				Idle:                determineAgentState(screen, string(target.AgentType)) == "idle",
				RecentHumanActivity: recentHumanActivity(clients, target.PaneID, time.Now(), typingQuiet, clientsErr),
				TypedText:           agent.TypedTextState(styled, agent.AgentType(target.AgentType)),
			}, nil
		},
		TurnEnd: func(ctx context.Context, target nudgeTarget) (*agentmail.TurnEndCheckResult, error) {
			ctx, cancel := context.WithTimeout(ctx, idleNudgeFetchTimeout)
			defer cancel()
			return newAgentMailClient(projectKey).TurnEndCheck(ctx, agentmail.TurnEndCheckRequest{
				ProjectKey:        projectKey,
				Tool:              nudgeTool(target.AgentType),
				FallbackAgentName: target.Agent,
				ToldBy:            agentmail.ToldByNtmIdleNudge,
			})
		},
		Release: func(ctx context.Context, target nudgeTarget, claim *agentmail.TurnEndCheckResult) error {
			if claim.ToldAt == nil || len(claim.MessageIDs) == 0 {
				return fmt.Errorf("the turn-end answer named no claim to release (ids %v)", claim.MessageIDs)
			}
			// Not bound to the poll's context: a poll ending must not keep a claim.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idleNudgeFetchTimeout)
			defer cancel()
			_, err := newAgentMailClient(projectKey).ReleaseNotices(ctx, agentmail.ReleaseNoticesRequest{
				ProjectKey: projectKey,
				AgentName:  cmp.Or(claim.AgentName, target.Agent),
				ToldBy:     agentmail.ToldByNtmIdleNudge,
				ToldAt:     *claim.ToldAt,
				MessageIDs: claim.MessageIDs,
			})
			return err
		},
		Record: func(agent string, msg agentmail.InboxMessage) {
			robot.GetAttentionFeed().RecordMailNotice(projectKey, agent, msg)
		},
		Send: func(target nudgeTarget, text string) error {
			return tmux.SendKeysForAgentDoubleEnter(target.PaneID, text, target.AgentType)
		},
	}
}

// errNoAgentRegistry means the session has no agent registry yet, so no agent
// has a name to fetch mail for.
var errNoAgentRegistry = errors.New("session has no agent registry yet")

// nudgeableAgentTypes are the agents whose input line takes a pasted prompt and
// whose idle screen ntm recognizes.
var nudgeableAgentTypes = map[tmux.AgentType]bool{tmux.AgentClaude: true, tmux.AgentCodex: true}

// nudgeTargets joins the registry's pane IDs with the session's live panes.
// The registry, not the spawn manifest, is the source, because ntm add records
// added agents there and not in the manifest. Matching by pane ID means a
// reminder reaches exactly the agent it names. A pane's type is the one ntm set
// on it (@ntm_type, or its title).
func nudgeTargets(registry *agentmail.SessionAgentRegistry, panes []tmux.Pane) []nudgeTarget {
	var targets []nudgeTarget
	for _, pane := range panes {
		name := registry.PaneIDMap[pane.ID]
		if name == "" || !nudgeableAgentTypes[pane.Type.Canonical()] {
			continue
		}
		targets = append(targets, nudgeTarget{PaneID: pane.ID, AgentType: pane.Type, Agent: name, Pane: pane})
	}
	return targets
}
