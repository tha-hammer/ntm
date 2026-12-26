// Package agentsmd writes the AGENTS.md file that tells coding agents how to
// work in a project and which ntm commands to use.
package agentsmd

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/Dicklesworthstone/ntm/internal/git"
	"github.com/Dicklesworthstone/ntm/internal/util"
)

// FileName is the agent instruction file, at the root of a project.
const FileName = "AGENTS.md"

// commandsMarker identifies the ntm command section, so it is added only once.
const commandsMarker = "<!-- ntm:commands -->"

// CommandsSection tells agents to use ntm instead of raw tmux. New files end
// with it, and it is appended to files that lack it.
//
//go:embed ntm_commands.md
var CommandsSection string

// Change reports what Ensure did.
type Change int

const (
	Unchanged Change = iota
	Created
	Appended
)

type projectLanguage struct {
	Name  string
	Rules string
}

type agentsTemplateData struct {
	ProjectName   string
	Language      string
	LanguageRules string
	GeneratedAt   string
}

const agentsTemplate = `# AGENTS.md - NTM Agent Instructions

<INSTRUCTIONS>
## Project
- Name: {{.ProjectName}}
- Language: {{.Language}}
- Generated: {{.GeneratedAt}}

## Workflow
- Read AGENTS.md and README.md before starting work.
- Make focused, logical commits with detailed messages explaining the "why".
- Push after committing so other agents and CI can see your work.
- Use bd for issue tracking; do not edit .beads files directly.
- Use bv --robot-triage to pick the next bead.
- Use Agent Mail (MCP) for coordination and file reservations.
- Use cass and cm to reuse prior context when needed.

## Issue Tracking (bd)
- bd ready --json
- bd update <id> --claim --json
- bd close <id> --reason "Completed" --json

## Triage (bv)
- bv --robot-triage

## Agent Mail (MCP)
- ensure_project then register_agent using the absolute project path
- reserve files before editing (file_reservation_paths)
- fetch_inbox, acknowledge_message, send_message for coordination

## Context Tools
- cass search "query" --robot --limit 5
- cm context "task" --json

## Language-Specific Rules
{{.LanguageRules}}

## Safety

### Destructive Git Operations — BANNED
- NEVER run: git reset --hard, git clean -fd, git push --force, git checkout -- .
- These destroy work from concurrent agents and are unrecoverable.
- If you need to undo changes, use git revert to create a new commit instead.

### Destructive Filesystem Operations
- NEVER run rm -rf on project directories or broad glob patterns.
- Bulk deletes (removing multiple files) require explicit user approval.
- Never delete files or directories without explicit approval.

### Dirty Worktree Discipline
- Never stash or revert other agents' uncommitted work.
- Treat unknown/unexpected changes in the worktree as someone else's work in progress.
- Multiple agents work concurrently — files change constantly during sessions.

### No File Proliferation
- Prefer editing existing files over creating new ones.
- Do not create documentation files (*.md, README) unless explicitly requested.
- Avoid bulk mechanical edits; make small, reviewed changes.

### Verification
- Test after substantive changes using the project's test commands.
- Check git status after committing — more changes may appear from concurrent agents.
- Never claim something is "clean" or "passing" without actually verifying.

### Coordination
- Respect Agent Mail locks when present.
- Check beads/bv for task assignments before starting new work.
- Do not merge PRs — mine them for ideas, implement independently, close with explanation.
</INSTRUCTIONS>
`

func detectProjectLanguage(projectDir string) projectLanguage {
	if fileExists(filepath.Join(projectDir, "go.mod")) {
		return projectLanguage{Name: "Go", Rules: goLanguageRules}
	}
	if fileExists(filepath.Join(projectDir, "pyproject.toml")) || fileExists(filepath.Join(projectDir, "requirements.txt")) {
		return projectLanguage{Name: "Python", Rules: pythonLanguageRules}
	}
	if fileExists(filepath.Join(projectDir, "package.json")) {
		return projectLanguage{Name: "Node", Rules: nodeLanguageRules}
	}
	if fileExists(filepath.Join(projectDir, "Cargo.toml")) {
		return projectLanguage{Name: "Rust", Rules: rustLanguageRules}
	}
	return projectLanguage{Name: "Generic", Rules: genericLanguageRules}
}

const (
	goLanguageRules = `- Build: go build ./...
- Test: go test ./...
- Format: gofmt or goimports
- Use the Go version specified in go.mod`

	pythonLanguageRules = `- Test: python -m pytest or pytest
- Format: black (if configured)
- Lint/type: ruff or mypy if configured`

	nodeLanguageRules = `- Install: npm install (or yarn/pnpm if repo uses it)
- Test: npm test
- Lint/format: npm run lint / npm run format if configured`

	rustLanguageRules = `- Build: cargo build
- Test: cargo test
- Format: cargo fmt
- Lint: cargo clippy`

	genericLanguageRules = `- Use the project's documented build/test/format commands
- Do not introduce new toolchains without approval`
)

func renderAgentsTemplate(projectDir string) (string, error) {
	lang := detectProjectLanguage(projectDir)
	data := agentsTemplateData{
		ProjectName:   filepath.Base(projectDir),
		Language:      lang.Name,
		LanguageRules: lang.Rules,
		GeneratedAt:   time.Now().Format(time.RFC3339),
	}

	tpl, err := template.New("agents").Parse(agentsTemplate)
	if err != nil {
		return "", fmt.Errorf("parse AGENTS template: %w", err)
	}

	var buf bytes.Buffer
	if err := tpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render AGENTS template: %w", err)
	}

	content := strings.TrimSpace(buf.String()) + "\n\n" + CommandsSection
	return content, nil
}

// Ensure makes sure projectDir has an AGENTS.md with the ntm command section.
// A missing file is created from the template. An existing file keeps all its
// text and gets the section appended once. With force, an existing file is
// replaced by the template.
func Ensure(projectDir string, force bool) (Change, error) {
	path := filepath.Join(projectDir, FileName)
	// Lstat, so a broken symlink is reported by the read below, not replaced.
	_, statErr := os.Lstat(path)
	if force || os.IsNotExist(statErr) {
		content, err := renderAgentsTemplate(projectDir)
		if err != nil {
			return Unchanged, err
		}
		if err := util.AtomicWriteFile(path, []byte(content), 0644); err != nil {
			return Unchanged, fmt.Errorf("write AGENTS.md: %w", err)
		}
		return Created, nil
	}

	existing, err := os.ReadFile(path)
	if err != nil {
		return Unchanged, fmt.Errorf("read AGENTS.md: %w", err)
	}
	if bytes.Contains(existing, []byte(commandsMarker)) {
		return Unchanged, nil
	}
	if err := appendCommands(path, existing); err != nil {
		return Unchanged, fmt.Errorf("append to AGENTS.md: %w", err)
	}
	return Appended, nil
}

// appendCommands adds the section after one blank line. It opens the file for
// appending, so the existing bytes, file mode and any symlink stay as they are.
func appendCommands(path string, existing []byte) error {
	separator := "\n"
	switch {
	case len(existing) == 0:
		separator = ""
	case !bytes.HasSuffix(existing, []byte("\n")):
		separator = "\n\n"
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(separator + CommandsSection)
	return errors.Join(writeErr, f.Close())
}

// WorkDirResult reports what PrepareWorkDir did.
type WorkDirResult struct {
	Agents         Change
	GitInitialized bool
}

// PrepareWorkDir readies a session's work directory for agents. It ensures
// AGENTS.md and, when ntm just created the directory, makes it a git repository
// whose first commit holds that file, so agent worktrees contain it too. In an
// existing directory nothing is committed. The steps are independent: one
// failing does not stop the other, and callers report the error and carry on.
func PrepareWorkDir(dir string, dirCreated bool) (WorkDirResult, error) {
	var result WorkDirResult
	var agentsErr, gitErr error

	result.Agents, agentsErr = Ensure(dir, false)
	if dirCreated {
		var files []string
		if agentsErr == nil {
			files = append(files, FileName)
		}
		if result.GitInitialized, gitErr = git.InitRepository(dir, files...); gitErr != nil {
			gitErr = fmt.Errorf("git init failed: %w", gitErr)
		}
	}
	return result, errors.Join(agentsErr, gitErr)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
