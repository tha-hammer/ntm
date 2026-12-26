package cli

import (
	"log/slog"

	"github.com/Dicklesworthstone/ntm/internal/agentsmd"
	"github.com/Dicklesworthstone/ntm/internal/output"
)

// prepareProjectDir gives a session's work directory an AGENTS.md with the ntm
// commands. A directory ntm just created also becomes a git repository with an
// initial commit, so agents can use worktrees in it. Best effort, like
// `ntm quick`'s git init: a failure is reported and never blocks the session.
// JSON mode stays silent on stdout and logs instead.
func prepareProjectDir(dir string, dirCreated bool) {
	result, err := agentsmd.PrepareWorkDir(dir, dirCreated)
	if IsJSONOutput() {
		if err != nil {
			slog.Default().Warn("preparing project directory failed", "dir", dir, "error", err)
		}
		return
	}

	printAgentsFileChange(result.Agents)
	if err != nil {
		output.PrintWarningf("Preparing %s: %v", dir, err)
	} else if result.GitInitialized {
		output.PrintSuccess("Initialized git repository")
	}
}

func printAgentsFileChange(change agentsmd.Change) {
	switch change {
	case agentsmd.Created:
		output.PrintSuccess("Created AGENTS.md")
	case agentsmd.Appended:
		output.PrintSuccess("Added ntm commands to AGENTS.md")
	}
}
