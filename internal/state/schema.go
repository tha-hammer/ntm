// Package state provides durable SQLite-backed storage for NTM orchestration state.
// This enables crash recovery, session re-attach, and event-driven UIs.
package state

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/agent"
)

//go:embed migrations/*.sql
var migrations embed.FS

// SessionStatus represents the state of an NTM session.
type SessionStatus string

const (
	SessionActive     SessionStatus = "active"
	SessionPaused     SessionStatus = "paused"
	SessionTerminated SessionStatus = "terminated"
)

// AgentStatus represents the operational state of an agent.
type AgentStatus string

const (
	AgentIdle    AgentStatus = "idle"
	AgentWorking AgentStatus = "working"
	AgentError   AgentStatus = "error"
	AgentCrashed AgentStatus = "crashed"
)

// AgentType represents the type of AI agent.
type AgentType = agent.AgentType

const (
	AgentTypeClaude = agent.AgentTypeClaudeCode
	AgentTypeCodex  = agent.AgentTypeCodex
	AgentTypeGemini = agent.AgentTypeGemini
)

// TaskStatus represents the state of a task.
type TaskStatus string

const (
	TaskPending   TaskStatus = "pending"
	TaskAssigned  TaskStatus = "assigned"
	TaskWorking   TaskStatus = "working"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
)

// TaskResult represents the outcome of a completed task.
type TaskResult string

const (
	TaskResultSuccess TaskResult = "success"
	TaskResultFailure TaskResult = "failure"
	TaskResultPartial TaskResult = "partial"
)

// ApprovalStatus represents the state of an approval request.
type ApprovalStatus string

const (
	ApprovalPending  ApprovalStatus = "pending"
	ApprovalApproved ApprovalStatus = "approved"
	ApprovalDenied   ApprovalStatus = "denied"
	ApprovalExpired  ApprovalStatus = "expired"
)

// Session represents an NTM orchestration session.
type Session struct {
	ID               string        `json:"id"`
	Name             string        `json:"name"`
	ProjectPath      string        `json:"project_path"`
	CreatedAt        time.Time     `json:"created_at"`
	Status           SessionStatus `json:"status"`
	ConfigSnapshot   string        `json:"config_snapshot,omitempty"`   // JSON of config at spawn time
	CoordinatorAgent string        `json:"coordinator_agent,omitempty"` // Agent Mail name
}

// Agent represents an AI agent within a session.
type Agent struct {
	ID              string      `json:"id"`
	SessionID       string      `json:"session_id"`
	Name            string      `json:"name"` // Agent Mail name (e.g., "GreenLake")
	Type            AgentType   `json:"type"` // cc, cod, gmi
	Model           string      `json:"model,omitempty"`
	TmuxPaneID      string      `json:"tmux_pane_id,omitempty"`
	LastSeen        *time.Time  `json:"last_seen,omitempty"`
	Status          AgentStatus `json:"status"`
	CurrentTaskID   string      `json:"current_task_id,omitempty"`
	PerformanceData string      `json:"performance_data,omitempty"` // JSON of performance stats
}

// Task represents a unit of work assigned to an agent.
type Task struct {
	ID            string      `json:"id"`
	SessionID     string      `json:"session_id"`
	AgentID       string      `json:"agent_id,omitempty"`
	BeadID        string      `json:"bead_id,omitempty"`
	CorrelationID string      `json:"correlation_id,omitempty"`
	ContextPackID string      `json:"context_pack_id,omitempty"`
	Status        TaskStatus  `json:"status"`
	CreatedAt     time.Time   `json:"created_at"`
	AssignedAt    *time.Time  `json:"assigned_at,omitempty"`
	CompletedAt   *time.Time  `json:"completed_at,omitempty"`
	Result        *TaskResult `json:"result,omitempty"`
}

// Reservation represents a file reservation (advisory lock) for an agent.
type Reservation struct {
	ID              int64      `json:"id"`
	SessionID       string     `json:"session_id"`
	AgentID         string     `json:"agent_id"`
	PathPattern     string     `json:"path_pattern"`
	Exclusive       bool       `json:"exclusive"`
	CorrelationID   string     `json:"correlation_id,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	ExpiresAt       time.Time  `json:"expires_at"`
	ReleasedAt      *time.Time `json:"released_at,omitempty"`
	ForceReleasedBy string     `json:"force_released_by,omitempty"`
}

// Approval represents a pending approval request for a sensitive action.
type Approval struct {
	ID            string         `json:"id"`
	Action        string         `json:"action"`
	Resource      string         `json:"resource"`
	Reason        string         `json:"reason,omitempty"`
	RequestedBy   string         `json:"requested_by"`
	CorrelationID string         `json:"correlation_id,omitempty"`
	RequiresSLB   bool           `json:"requires_slb"` // "Stop, Look, Broadcast"
	CreatedAt     time.Time      `json:"created_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
	Status        ApprovalStatus `json:"status"`
	ApprovedBy    string         `json:"approved_by,omitempty"`
	ApprovedAt    *time.Time     `json:"approved_at,omitempty"`
	DeniedReason  string         `json:"denied_reason,omitempty"`
}

// ContextPack represents a pre-built context prompt for a task.
type ContextPack struct {
	ID             string    `json:"id"`
	BeadID         string    `json:"bead_id"`
	AgentType      AgentType `json:"agent_type"`
	RepoRev        string    `json:"repo_rev"`
	CorrelationID  string    `json:"correlation_id,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	TokenCount     int       `json:"token_count,omitempty"`
	RenderedPrompt string    `json:"rendered_prompt,omitempty"`
}

// ToolHealth records the health status of ecosystem tools.
type ToolHealth struct {
	Tool         string     `json:"tool"`
	Version      string     `json:"version,omitempty"`
	Capabilities string     `json:"capabilities,omitempty"` // JSON array
	LastOK       *time.Time `json:"last_ok,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
}

// BeadStatus represents the state of a bead assignment.
type BeadStatus string

const (
	BeadStatusAssigned   BeadStatus = "assigned"
	BeadStatusWorking    BeadStatus = "working"
	BeadStatusCompleted  BeadStatus = "completed"
	BeadStatusFailed     BeadStatus = "failed"
	BeadStatusReassigned BeadStatus = "reassigned"
)

// BeadHistoryEntry represents a state transition for a bead.
type BeadHistoryEntry struct {
	ID           int64      `json:"id"`
	SessionID    string     `json:"session_id,omitempty"`
	BeadID       string     `json:"bead_id"`
	BeadTitle    string     `json:"bead_title,omitempty"`
	FromStatus   BeadStatus `json:"from_status,omitempty"` // Empty for initial assignment
	ToStatus     BeadStatus `json:"to_status"`
	AgentID      string     `json:"agent_id,omitempty"`
	AgentType    string     `json:"agent_type,omitempty"` // cc, cod, gmi
	AgentName    string     `json:"agent_name,omitempty"` // Agent Mail name
	Pane         int        `json:"pane,omitempty"`
	Trigger      string     `json:"trigger,omitempty"`     // What caused the transition
	Reason       string     `json:"reason,omitempty"`      // Additional context
	PromptSent   string     `json:"prompt_sent,omitempty"` // Prompt at time of assignment
	RetryCount   int        `json:"retry_count,omitempty"`
	TransitionAt time.Time  `json:"transition_at"`
}

// MigrationInfo tracks applied migrations.
type MigrationInfo struct {
	Version   int       `json:"version"`
	Name      string    `json:"name"`
	AppliedAt time.Time `json:"applied_at"`
}

// GetMigrationFiles returns a sorted list of migration file names.
func GetMigrationFiles() ([]string, error) {
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read migrations dir: %w", err)
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	return files, nil
}

// ReadMigration reads the content of a migration file.
func ReadMigration(filename string) (string, error) {
	data, err := migrations.ReadFile(filepath.Join("migrations", filename))
	if err != nil {
		return "", fmt.Errorf("read migration %s: %w", filename, err)
	}
	return string(data), nil
}

// dropToldRecordsVersion is migration 019, which drops told_records. It waits
// until Agent Mail has the table's rows (see ToldImport).
const dropToldRecordsVersion = 19

// ToldImportRows is what ToldImport sends Agent Mail before told_records is
// dropped: every told record and every mail snooze that hasn't ended.
type ToldImportRows struct {
	Told    []ToldRecord
	Snoozes []MailSnooze
}

// ToldImport sends told_records' rows to Agent Mail before migration 019 drops
// the table. It must return nil only when Agent Mail saved or already had every
// record. internal/cli sets it; while it is nil or fails, ApplyMigrations stops
// before 019, keeps the rows and tries again on the next open.
var ToldImport func(ctx context.Context, rows ToldImportRows) error

// ApplyMigrations applies all pending migrations to the database.
func ApplyMigrations(db *sql.DB) error {
	return applyMigrationsUpTo(db, math.MaxInt)
}

// applyMigrationsUpTo applies the pending migrations whose version is at most
// lastVersion, in order.
func applyMigrationsUpTo(db *sql.DB, lastVersion int) error {
	// Create migrations table if not exists
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS _migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}

	// Get list of migration files
	files, err := GetMigrationFiles()
	if err != nil {
		return err
	}

	// Get applied migrations
	rows, err := db.Query("SELECT version FROM _migrations ORDER BY version")
	if err != nil {
		return fmt.Errorf("query applied migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	applied := make(map[int]bool)
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			return fmt.Errorf("scan migration version: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate migrations: %w", err)
	}
	_ = rows.Close() // Explicitly close to release read lock before executing write transactions

	// Apply pending migrations
	for _, filename := range files {
		// Parse version from filename (e.g., "001_initial.sql" -> 1)
		var version int
		n, _ := fmt.Sscanf(filename, "%03d_", &version)
		if n != 1 {
			return fmt.Errorf("parse migration version from %s: invalid format", filename)
		}

		if version > lastVersion {
			break
		}
		if applied[version] {
			continue // Already applied
		}

		// Read and execute migration
		content, err := ReadMigration(filename)
		if err != nil {
			return err
		}

		var guard migrationGuard
		if version == dropToldRecordsVersion {
			imported, err := importToldRecordsBeforeDrop(db)
			if err != nil {
				slog.Warn("told records not imported yet", "reason", err.Error())
				return nil
			}
			guard = func(ctx context.Context, conn *sql.Conn) error {
				return toldRecordsAllImported(ctx, conn, imported)
			}
		}

		if err := applyMigrationGuarded(db, version, filename, content, guard); err != nil {
			if errors.Is(err, errMigrationDeferred) {
				slog.Warn("told records not imported yet", "reason", err.Error())
				return nil
			}
			return err
		}
	}

	return nil
}

// errMigrationDeferred marks a migration that waits for a later open.
var errMigrationDeferred = errors.New("migration deferred")

// migrationGuard runs inside a migration's write lock, before the migration.
// An error wrapping errMigrationDeferred leaves the migration for a later open.
type migrationGuard func(ctx context.Context, conn *sql.Conn) error

// importToldRecordsBeforeDrop sends told_records' rows (and the mail snoozes
// that haven't ended) through ToldImport and returns the rows it sent. With no
// table or no rows there is nothing to send and it returns nil. It reads the
// database directly: Store.Migrate holds the store lock while this runs.
func importToldRecordsBeforeDrop(db *sql.DB) ([]ToldRecord, error) {
	told, err := toldRecordsToImport(db)
	if err != nil {
		return nil, err
	}
	if len(told) == 0 {
		return nil, nil
	}
	snoozes, err := activeMailSnoozes(db, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if ToldImport == nil {
		return nil, fmt.Errorf("no import hook set for %d told records", len(told))
	}
	if err := ToldImport(context.Background(), ToldImportRows{Told: told, Snoozes: snoozes}); err != nil {
		return nil, fmt.Errorf("import %d told records: %w", len(told), err)
	}
	return told, nil
}

// toldRecordsAllImported checks, under the migration's write lock, that every
// told_records row was among the imported ones. Another ntm process can add a
// row after the import read the table; dropping it then would lose that row.
func toldRecordsAllImported(ctx context.Context, conn *sql.Conn, imported []ToldRecord) error {
	type key struct {
		project, agent string
		message        int64
	}
	sent := make(map[key]bool, len(imported))
	for _, rec := range imported {
		sent[key{rec.ProjectKey, strings.ToLower(rec.AgentName), rec.MessageID}] = true
	}
	var tables int
	if err := conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'told_records'`,
	).Scan(&tables); err != nil {
		return fmt.Errorf("check told records: %w", err)
	}
	if tables == 0 {
		return nil
	}
	rows, err := conn.QueryContext(ctx, `SELECT project_key, agent_name, message_id FROM told_records`)
	if err != nil {
		return fmt.Errorf("check told records: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.project, &k.agent, &k.message); err != nil {
			return fmt.Errorf("check told records: %w", err)
		}
		k.agent = strings.ToLower(k.agent)
		if !sent[k] {
			return fmt.Errorf("%w: told record %s %s #%d was added after the import read the table",
				errMigrationDeferred, k.project, k.agent, k.message)
		}
	}
	return rows.Err()
}

// applyMigration runs one migration unless another process got there first.
// Any ntm process can be the first to use a new state.db, so several can reach
// the same pending migration at once. BEGIN IMMEDIATE takes the write lock before
// the applied check, which makes the check and the migration one atomic step.
func applyMigration(db *sql.DB, version int, filename, content string) error {
	return applyMigrationGuarded(db, version, filename, content, nil)
}

// applyMigrationGuarded is applyMigration that first runs guard, when set,
// inside the write lock; a guard error rolls the migration back.
func applyMigrationGuarded(db *sql.DB, version int, filename, content string, guard migrationGuard) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get connection for migration %s: %w", filename, err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin transaction for migration %s: %w", filename, err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()

	var applied int
	if err := conn.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM _migrations WHERE version = ?", version,
	).Scan(&applied); err != nil {
		return fmt.Errorf("check migration %s: %w", filename, err)
	}
	if applied > 0 {
		return nil
	}

	if guard != nil {
		if err := guard(ctx, conn); err != nil {
			return err
		}
	}

	if _, err := conn.ExecContext(ctx, content); err != nil {
		return fmt.Errorf("execute migration %s: %w", filename, err)
	}

	if _, err := conn.ExecContext(ctx,
		"INSERT INTO _migrations (version, name) VALUES (?, ?)",
		version, filename,
	); err != nil {
		return fmt.Errorf("record migration %s: %w", filename, err)
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit migration %s: %w", filename, err)
	}
	committed = true
	return nil
}
