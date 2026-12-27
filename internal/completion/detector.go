// Package completion provides detection for when agents complete their assigned work.
package completion

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"sync"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/assignment"
	"github.com/Dicklesworthstone/ntm/internal/tmux"
)

// DetectionMethod describes how completion was detected
type DetectionMethod string

const (
	// MethodBeadClosed indicates the bead was detected as closed in br
	MethodBeadClosed DetectionMethod = "bead_closed"
	// MethodPatternMatch indicates completion phrase was found in output
	MethodPatternMatch DetectionMethod = "pattern_match"
	// MethodIdle indicates no activity for threshold duration
	MethodIdle DetectionMethod = "idle"
	// MethodAgentMail indicates agent sent completion message
	MethodAgentMail DetectionMethod = "agent_mail"
	// MethodPaneLost indicates the pane no longer exists
	MethodPaneLost DetectionMethod = "pane_lost"
)

// CompletionEvent represents a detected completion
type CompletionEvent struct {
	Pane       int             `json:"pane"`
	AgentType  string          `json:"agent_type"`
	BeadID     string          `json:"bead_id"`
	Method     DetectionMethod `json:"method"`
	Timestamp  time.Time       `json:"timestamp"`
	Duration   time.Duration   `json:"duration"`    // How long agent worked
	Output     string          `json:"output"`      // Last N lines (for debugging)
	IsFailed   bool            `json:"is_failed"`   // True if failure detected
	FailReason string          `json:"fail_reason"` // Reason for failure
}

// DetectionConfig configures the detector behavior
type DetectionConfig struct {
	PollInterval      time.Duration // Interval for bead status polling (default 5s)
	IdleThreshold     time.Duration // Duration of inactivity to consider complete (default 120s)
	RetryOnError      bool          // Retry failed checks (default true)
	RetryInterval     time.Duration // Time between retries (default 10s)
	MaxRetries        int           // Max retries before giving up (default 3)
	DedupWindow       time.Duration // Prevent duplicate events (default 5s)
	GracefulDegrading bool          // Fall back to lesser methods (default true)
	CaptureLines      int           // Lines to capture for pattern matching (default 50)
}

// DefaultConfig returns sensible default configuration
func DefaultConfig() DetectionConfig {
	return DetectionConfig{
		PollInterval:      5 * time.Second,
		IdleThreshold:     120 * time.Second,
		RetryOnError:      true,
		RetryInterval:     10 * time.Second,
		MaxRetries:        3, // Canonical default: config.RetryConfig.Completion.MaxAttempts
		DedupWindow:       5 * time.Second,
		GracefulDegrading: true,
		CaptureLines:      50,
	}
}

// CompletionDetector monitors agents for work completion
type CompletionDetector struct {
	Session     string
	Config      DetectionConfig
	Store       *assignment.AssignmentStore
	Patterns    []*regexp.Regexp // Completion patterns
	FailPattern []*regexp.Regexp // Failure patterns

	mu              sync.RWMutex
	activityTracker map[int]*activityState // pane -> activity state
	recentEvents    map[string]time.Time   // assignment attempt key -> last event time (for dedup)
	brAvailable     *bool                  // nil = unknown, cached after first check
}

// activityState tracks output activity per pane
type activityState struct {
	assignmentKey  string
	lastOutputTime time.Time
	lastOutput     string
	burstStarted   time.Time
	burstActive    bool
}

// Default completion patterns (case-insensitive)
var defaultCompletionPatterns = []string{
	`(?i)bead\s+\S+\s+complete`,
	`(?i)task\s+\S+\s+(done|finished|complete)`,
	`(?i)closing\s+bead`,
	`(?i)br\s+(close|update.*closed)`,
	`(?i)marked\s+as\s+complete`,
	`(?i)successfully\s+completed`,
	`(?i)work\s+complete`,
	`(?i)finished\s+working`,
}

// Default failure patterns (case-insensitive)
var defaultFailurePatterns = []string{
	`(?i)unable\s+to\s+complete`,
	`(?i)cannot\s+proceed`,
	`(?i)blocked\s+by`,
	`(?i)giving\s+up`,
	`(?i)need\s+help`,
	`(?i)failed\s+to`,
	`(?i)error:.*fatal`,
	`(?i)aborting`,
}

// New creates a new CompletionDetector with default configuration
func New(session string, store *assignment.AssignmentStore) *CompletionDetector {
	return NewWithConfig(session, store, DefaultConfig())
}

// NewWithConfig creates a new CompletionDetector with custom configuration
func NewWithConfig(session string, store *assignment.AssignmentStore, cfg DetectionConfig) *CompletionDetector {
	d := &CompletionDetector{
		Session:         session,
		Config:          cfg,
		Store:           store,
		activityTracker: make(map[int]*activityState),
		recentEvents:    make(map[string]time.Time),
	}

	// Compile default patterns
	for _, p := range defaultCompletionPatterns {
		if re, err := regexp.Compile(p); err == nil {
			d.Patterns = append(d.Patterns, re)
		}
	}
	for _, p := range defaultFailurePatterns {
		if re, err := regexp.Compile(p); err == nil {
			d.FailPattern = append(d.FailPattern, re)
		}
	}

	return d
}

// AddPattern adds a custom completion pattern
func (d *CompletionDetector) AddPattern(pattern string) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("invalid pattern %q: %w", pattern, err)
	}
	d.mu.Lock()
	d.Patterns = append(d.Patterns, re)
	d.mu.Unlock()
	return nil
}

// AddFailurePattern adds a custom failure pattern
func (d *CompletionDetector) AddFailurePattern(pattern string) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("invalid pattern %q: %w", pattern, err)
	}
	d.mu.Lock()
	d.FailPattern = append(d.FailPattern, re)
	d.mu.Unlock()
	return nil
}

// Watch starts continuous monitoring and returns a channel of completion events.
// The channel is closed when the context is cancelled.
func (d *CompletionDetector) Watch(ctx context.Context) <-chan CompletionEvent {
	events := make(chan CompletionEvent, 10)

	go func() {
		defer close(events)

		ticker := time.NewTicker(d.Config.PollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.checkAll(ctx, events)
			}
		}
	}()

	return events
}

// checkAll checks all active assignments for completion
func (d *CompletionDetector) checkAll(ctx context.Context, events chan<- CompletionEvent) {
	if d.Store == nil {
		return
	}

	// Reload the store from disk before scanning. The detector is handed the
	// watch loop's store instance at construction, but post-startup dispatches
	// are recorded by a SEPARATE store instance in
	// internal/cli/assign.go::executeAssignmentsEnhanced (which does its own
	// LoadStore + Assign + Save). Without reloading, the detector's in-memory
	// view is frozen at startup: it never observes anything dispatched later,
	// so it never marks those beads completed and never releases their panes —
	// stale `assigned` records pile up and permanently mark every pane busy,
	// killing the autonomous loop after ~(pane count) dispatches. Reloading
	// here makes each tick observe the current on-disk assignment state. A
	// reload failure is non-fatal — fall back to the existing in-memory view.
	if err := d.Store.Load(); err != nil {
		slog.Warn("completion detector failed to reload assignment store; using in-memory view", "session", d.Session, "error", err)
	}

	assignments := d.Store.ListActive()
	for _, a := range assignments {
		select {
		case <-ctx.Done():
			return
		default:
			if event := d.checkAssignment(ctx, a); event != nil {
				// Check dedup window
				d.mu.Lock()
				now := time.Now()
				if !d.recordEventLocked(a, now) {
					d.mu.Unlock()
					continue
				}
				delete(d.activityTracker, a.Pane)
				d.mu.Unlock()

				// Update assignment store
				if event.IsFailed {
					if err := d.Store.MarkFailed(a.BeadID, event.FailReason); err != nil {
						slog.Warn("failed to mark assignment as failed", "bead", a.BeadID, "error", err)
					}
				} else {
					if err := d.Store.MarkCompleted(a.BeadID); err != nil {
						slog.Warn("failed to mark assignment as completed", "bead", a.BeadID, "error", err)
					}
				}

				select {
				case events <- *event:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// checkAssignment checks a single assignment for completion
func (d *CompletionDetector) checkAssignment(ctx context.Context, a *assignment.Assignment) *CompletionEvent {
	startTime := a.AssignedAt
	if a.StartedAt != nil {
		startTime = *a.StartedAt
	}

	// Build tmux target
	target := fmt.Sprintf("%s.%d", d.Session, a.Pane)

	// 1. Check if pane exists
	panes, err := tmux.GetPanesContext(ctx, d.Session)
	if err != nil {
		return nil // Can't check, try later
	}

	paneExists := false
	for _, p := range panes {
		if p.Index == a.Pane {
			paneExists = true
			break
		}
	}

	if !paneExists {
		return &CompletionEvent{
			Pane:       a.Pane,
			AgentType:  a.AgentType,
			BeadID:     a.BeadID,
			Method:     MethodPaneLost,
			Timestamp:  time.Now(),
			Duration:   time.Since(startTime),
			IsFailed:   true,
			FailReason: "pane no longer exists (agent crashed)",
		}
	}

	// 2. Check bead status via br (most reliable)
	if d.isBrAvailable() {
		if closed, err := d.checkBeadClosed(ctx, a.BeadID); err == nil && closed {
			output, _ := tmux.CapturePaneOutputContext(ctx, target, d.Config.CaptureLines)
			return &CompletionEvent{
				Pane:      a.Pane,
				AgentType: a.AgentType,
				BeadID:    a.BeadID,
				Method:    MethodBeadClosed,
				Timestamp: time.Now(),
				Duration:  time.Since(startTime),
				Output:    truncateOutput(output, 500),
			}
		}
	}

	// 3. Capture pane output for pattern/idle detection
	output, err := tmux.CapturePaneOutputContext(ctx, target, d.Config.CaptureLines)
	if err != nil {
		// Can't capture, rely on bead polling
		return nil
	}

	// 4. Check for failure patterns
	if reason := d.matchFailurePatterns(output); reason != "" {
		return &CompletionEvent{
			Pane:       a.Pane,
			AgentType:  a.AgentType,
			BeadID:     a.BeadID,
			Method:     MethodPatternMatch,
			Timestamp:  time.Now(),
			Duration:   time.Since(startTime),
			Output:     truncateOutput(output, 500),
			IsFailed:   true,
			FailReason: reason,
		}
	}

	// 5. Check for completion patterns — but ONLY as a SUCCESS when an
	// authoritative bead-closed check confirms it. The completion patterns
	// (e.g. `br\s+close`) also match the dispatch prompt's OWN ECHO: the
	// prompt text tells the agent to run `br close <id>`, so a crashed or slow
	// agent whose pane still shows the un-acted-on prompt would otherwise be
	// declared complete — silently dropping its work and (because completed
	// beads are suppressed from re-dispatch) stranding the bead forever. We
	// require br to report the bead actually closed before trusting the
	// pattern. When br is unavailable we cannot confirm, so we do NOT mark a
	// pattern-only match complete (a false completion is far worse than a
	// late one — the bead keeps getting watched and eventually times out).
	if d.matchCompletionPatterns(output) {
		if d.isBrAvailable() {
			if closed, err := d.checkBeadClosed(ctx, a.BeadID); err == nil && closed {
				return &CompletionEvent{
					Pane:      a.Pane,
					AgentType: a.AgentType,
					BeadID:    a.BeadID,
					Method:    MethodPatternMatch,
					Timestamp: time.Now(),
					Duration:  time.Since(startTime),
					Output:    truncateOutput(output, 500),
				}
			}
		}
		// Pattern matched but the bead is not (yet) closed: treat as not-done.
		// This is the prompt-echo case — keep watching rather than completing.
	}

	// 6. Check idle detection. An idle/stalled timeout is NOT a success: it
	// means the agent stopped producing output. If its bead is genuinely
	// closed, step 2 (or step 5) would already have reported a success this
	// tick, so reaching here with an idle timeout means the work is NOT done.
	// Re-confirm against br to be safe (the bead may have closed between the
	// step-2 check and now), then report FAILED so the pane is released and
	// the bead can be reassigned instead of being silently marked complete.
	if event := d.checkIdle(a, output, startTime); event != nil {
		if d.isBrAvailable() {
			if closed, err := d.checkBeadClosed(ctx, a.BeadID); err == nil && closed {
				event.Method = MethodBeadClosed
				event.IsFailed = false
				event.FailReason = ""
				return event
			}
		}
		event.IsFailed = true
		event.FailReason = fmt.Sprintf("agent idle for %s with bead %s still open (stalled or crashed)", d.Config.IdleThreshold, a.BeadID)
		return event
	}

	return nil
}

func assignmentAttemptKey(a *assignment.Assignment) string {
	if a == nil {
		return ""
	}

	timestamp := a.AssignedAt
	if timestamp.IsZero() {
		if a.StartedAt != nil {
			timestamp = *a.StartedAt
		} else {
			return fmt.Sprintf("%s:%d", a.BeadID, a.Pane)
		}
	}
	return fmt.Sprintf("%s:%d:%s", a.BeadID, a.Pane, timestamp.UTC().Format(time.RFC3339Nano))
}

func (d *CompletionDetector) pruneExpiredRecentEventsLocked(now time.Time) {
	if len(d.recentEvents) == 0 {
		return
	}
	for key, lastEvent := range d.recentEvents {
		if now.Sub(lastEvent) >= d.Config.DedupWindow {
			delete(d.recentEvents, key)
		}
	}
}

func (d *CompletionDetector) recordEventLocked(a *assignment.Assignment, now time.Time) bool {
	d.pruneExpiredRecentEventsLocked(now)
	key := assignmentAttemptKey(a)
	lastEvent, exists := d.recentEvents[key]
	if exists && now.Sub(lastEvent) < d.Config.DedupWindow {
		return false
	}
	d.recentEvents[key] = now
	return true
}

// CheckNow performs an immediate check for a specific pane
func (d *CompletionDetector) CheckNow(pane int) (*CompletionEvent, error) {
	if d.Store == nil {
		return nil, fmt.Errorf("no assignment store configured")
	}

	// Find assignment for this pane
	var target *assignment.Assignment
	for _, a := range d.Store.ListActive() {
		if a.Pane == pane {
			target = a
			break
		}
	}

	if target == nil {
		return nil, fmt.Errorf("no active assignment for pane %d", pane)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return d.checkAssignment(ctx, target), nil
}

// isBrAvailable checks if the br CLI is available (cached)
func (d *CompletionDetector) isBrAvailable() bool {
	d.mu.RLock()
	if d.brAvailable != nil {
		result := *d.brAvailable
		d.mu.RUnlock()
		return result
	}
	d.mu.RUnlock()

	// Check availability
	d.mu.Lock()
	defer d.mu.Unlock()

	// Double-check after acquiring write lock
	if d.brAvailable != nil {
		return *d.brAvailable
	}

	_, err := exec.LookPath("br")
	available := err == nil
	d.brAvailable = &available

	if !available && d.Config.GracefulDegrading {
		slog.Debug("completion detector using fallback detection because br CLI is unavailable", "session", d.Session)
	}

	return available
}

// checkBeadClosed uses br CLI to check if a bead is closed
func (d *CompletionDetector) checkBeadClosed(ctx context.Context, beadID string) (bool, error) {
	cmd := exec.CommandContext(ctx, "br", "show", beadID, "--json")
	cmd.WaitDelay = 2 * time.Second
	output, err := cmd.Output()
	if err != nil {
		return false, err
	}

	// Read the bead's own status: its dependencies list their statuses too.
	var issues []struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(output, &issues); err != nil {
		return false, fmt.Errorf("parse br show output: %w", err)
	}
	return len(issues) > 0 && issues[0].Status == "closed", nil
}

// matchCompletionPatterns checks output against completion patterns
func (d *CompletionDetector) matchCompletionPatterns(output string) bool {
	d.mu.RLock()
	patterns := d.Patterns
	d.mu.RUnlock()

	for _, re := range patterns {
		if re.MatchString(output) {
			return true
		}
	}
	return false
}

// matchFailurePatterns checks output against failure patterns, returns matched reason
func (d *CompletionDetector) matchFailurePatterns(output string) string {
	d.mu.RLock()
	patterns := d.FailPattern
	d.mu.RUnlock()

	for _, re := range patterns {
		if match := re.FindString(output); match != "" {
			return match
		}
	}
	return ""
}

// checkIdle detects completion via inactivity
func (d *CompletionDetector) checkIdle(a *assignment.Assignment, output string, startTime time.Time) *CompletionEvent {
	d.mu.Lock()
	defer d.mu.Unlock()

	key := assignmentAttemptKey(a)
	state, exists := d.activityTracker[a.Pane]
	if !exists || state.assignmentKey != key {
		state = &activityState{
			assignmentKey:  key,
			lastOutputTime: time.Now(),
			lastOutput:     output,
			burstActive:    true, // Start active so we can detect if it never outputs anything
			burstStarted:   time.Now(),
		}
		d.activityTracker[a.Pane] = state
		return nil
	}

	// Check if output changed
	if output != state.lastOutput {
		// Activity detected
		state.lastOutput = output
		state.lastOutputTime = time.Now()

		// Check for activity burst start
		if !state.burstActive {
			state.burstActive = true
			state.burstStarted = time.Now()
		}
		return nil
	}

	// Output unchanged - check for idle timeout after burst
	if state.burstActive && time.Since(state.lastOutputTime) >= d.Config.IdleThreshold {
		// Reset state
		state.burstActive = false

		return &CompletionEvent{
			Pane:      a.Pane,
			AgentType: a.AgentType,
			BeadID:    a.BeadID,
			Method:    MethodIdle,
			Timestamp: time.Now(),
			Duration:  time.Since(startTime),
			Output:    truncateOutput(output, 500),
		}
	}

	return nil
}

// truncateOutput limits output to maxLen characters
func truncateOutput(output string, maxLen int) string {
	if len(output) <= maxLen {
		return output
	}
	return "..." + output[len(output)-maxLen:]
}
