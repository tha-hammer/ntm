package agentsmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectProjectLanguage(t *testing.T) {
	tmpDir := t.TempDir()

	cases := []struct {
		name     string
		marker   string
		expected string
	}{
		{"go", "go.mod", "Go"},
		{"python", "pyproject.toml", "Python"},
		{"node", "package.json", "Node"},
		{"rust", "Cargo.toml", "Rust"},
	}

	for _, tc := range cases {
		dir := filepath.Join(tmpDir, tc.name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("failed to create dir %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, tc.marker), []byte("test"), 0644); err != nil {
			t.Fatalf("failed to write marker %s: %v", tc.marker, err)
		}

		lang := detectProjectLanguage(dir)
		if lang.Name != tc.expected {
			t.Errorf("detectProjectLanguage(%s) = %s, want %s", tc.name, lang.Name, tc.expected)
		}
	}
}

func TestRenderAgentsTemplateIncludesLanguage(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module example.com/test"), 0644); err != nil {
		t.Fatalf("failed to write go.mod: %v", err)
	}

	content, err := renderAgentsTemplate(tmpDir)
	if err != nil {
		t.Fatalf("renderAgentsTemplate failed: %v", err)
	}

	if !strings.Contains(content, "Language: Go") {
		t.Errorf("expected language line in template")
	}
	if !strings.Contains(content, "go test ./...") {
		t.Errorf("expected Go rules in template")
	}
}

// ensure runs Ensure, checks the reported change and returns the file content.
func ensure(t *testing.T, dir string, force bool, want Change) string {
	t.Helper()
	got, err := Ensure(dir, force)
	if err != nil {
		t.Fatalf("Ensure error = %v", err)
	}
	if got != want {
		t.Fatalf("Ensure change = %v, want %v", got, want)
	}
	content, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func writeAgents(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestCommandsSectionNamesHelpCommands(t *testing.T) {
	if !strings.HasPrefix(CommandsSection, commandsMarker+"\n") {
		t.Errorf("section must start with %q", commandsMarker)
	}
	for _, want := range []string{"`ntm --help`", "`ntm --robot-help`"} {
		if !strings.Contains(CommandsSection, want) {
			t.Errorf("section lacks %s", want)
		}
	}
}

func TestEnsureCreatesMissingFileOnce(t *testing.T) {
	dir := t.TempDir()
	created := ensure(t, dir, false, Created)
	if strings.Count(created, CommandsSection) != 1 {
		t.Fatal("new file must hold the ntm command section once")
	}
	if again := ensure(t, dir, false, Unchanged); again != created {
		t.Fatal("second run changed the file")
	}
}

func TestEnsureAppendsOnceAndKeepsExistingText(t *testing.T) {
	cases := map[string]struct{ existing, separator string }{
		"empty":               {"", ""},
		"no trailing newline": {"custom rules", "\n\n"},
		"trailing newline":    {"custom rules\n", "\n"},
		"CRLF":                {"custom\r\nrules\r\n", "\n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeAgents(t, dir, tc.existing)
			want := tc.existing + tc.separator + CommandsSection
			if got := ensure(t, dir, false, Appended); got != want {
				t.Fatalf("content = %q, want %q", got, want)
			}
			if got := ensure(t, dir, false, Unchanged); got != want {
				t.Fatal("second run changed the file")
			}
		})
	}
}

func TestEnsureForceReplacesFile(t *testing.T) {
	dir := t.TempDir()
	writeAgents(t, dir, "custom rules")
	if got := ensure(t, dir, true, Created); strings.Contains(got, "custom rules") {
		t.Fatal("force must replace the file with the template")
	}
}

func TestEnsureAppendsThroughSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "CLAUDE.md")
	if err := os.WriteFile(target, []byte("custom rules\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, FileName)
	if err := os.Symlink("CLAUDE.md", link); err != nil {
		t.Fatal(err)
	}

	ensure(t, dir, false, Appended)

	if got, err := os.Readlink(link); err != nil || got != "CLAUDE.md" {
		t.Fatalf("symlink = %q, %v; want it kept", got, err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %v, want 0600 kept", info.Mode().Perm())
	}
}

func TestEnsureReportsBrokenSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("missing.md", filepath.Join(dir, FileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(dir, false); err == nil {
		t.Fatal("Ensure error = nil, want error for a broken symlink")
	}
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPrepareWorkDirCommitsAgentsFileInNewDirectory(t *testing.T) {
	dir := t.TempDir()
	result, err := PrepareWorkDir(dir, true)
	if err != nil {
		t.Fatalf("PrepareWorkDir error = %v", err)
	}
	if result.Agents != Created || !result.GitInitialized {
		t.Fatalf("result = %+v, want AGENTS.md created and git initialized", result)
	}
	if got := gitOutput(t, dir, "ls-tree", "--name-only", "HEAD"); got != FileName {
		t.Fatalf("first commit holds %q, want %q", got, FileName)
	}
}

func TestPrepareWorkDirDoesNotCommitInExistingRepository(t *testing.T) {
	dir := t.TempDir()
	gitOutput(t, dir, "init")
	writeAgents(t, dir, "custom rules\n")
	gitOutput(t, dir, "add", FileName)
	gitOutput(t, dir, "-c", "user.email=t@example.com", "-c", "user.name=t",
		"-c", "commit.gpgsign=false", "commit", "--no-verify", "-m", "rules")

	result, err := PrepareWorkDir(dir, false)
	if err != nil {
		t.Fatalf("PrepareWorkDir error = %v", err)
	}
	if result.Agents != Appended || result.GitInitialized {
		t.Fatalf("result = %+v, want only an append", result)
	}
	if got := gitOutput(t, dir, "rev-list", "--count", "HEAD"); got != "1" {
		t.Fatalf("commit count = %s, want 1", got)
	}
}

func TestPrepareWorkDirStillInitializesGitWhenAgentsFileFails(t *testing.T) {
	dir := t.TempDir()
	// A directory in the file's place cannot be read as a file, even by root.
	if err := os.Mkdir(filepath.Join(dir, FileName), 0755); err != nil {
		t.Fatal(err)
	}
	result, err := PrepareWorkDir(dir, true)
	if err == nil {
		t.Fatal("PrepareWorkDir error = nil, want the AGENTS.md error")
	}
	if !result.GitInitialized {
		t.Fatal("git must be initialized even when AGENTS.md fails")
	}
}
