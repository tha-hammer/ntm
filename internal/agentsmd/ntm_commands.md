<!-- ntm:commands -->
## NTM Commands

This project runs in an ntm (Named Tmux Manager) session. Use `ntm` to work with sessions, panes and other agents. Do not call `tmux` directly: ntm knows which agent is in each pane, leaves the user's pane alone by default, and returns JSON.

Find commands:
- `ntm --robot-help`: guide to the robot commands. Start here.
- `ntm --help`: every ntm command. The output is long.
- `ntm <command> --help`: options for one command.
- `ntm --robot-capabilities`: every robot command and its parameters, as JSON.

Use the robot command in place of the tmux command:

| Task | Instead of | Use |
|------|------------|-----|
| List sessions, panes and agent states | `tmux ls`, `tmux list-panes` | `ntm --robot-status` |
| Get full state, with beads, alerts and mail | - | `ntm --robot-snapshot` |
| Read pane output | `tmux capture-pane` | `ntm --robot-tail=SESSION --panes=1,2 --lines=50` |
| Send a prompt to agents | `tmux send-keys` | `ntm --robot-send=SESSION --panes=2 --msg="your message"` |
| Check whether agents are busy | - | `ntm --robot-is-working=SESSION` |
| Wait until agents are idle | `sleep` loops | `ntm --robot-wait=SESSION --wait-until=idle --timeout=5m` |
| Stop an agent's current work | `tmux send-keys C-c` | `ntm --robot-interrupt=SESSION --panes=2` |
| Restart an agent pane | `tmux respawn-pane` | `ntm --robot-restart-pane=SESSION --panes=2` |
| Start a session with agents | `tmux new-session` | `ntm --robot-spawn=SESSION --spawn-cc=2 --spawn-wait` |

- Replace SESSION with the session name from `ntm --robot-status`.
- Preview a send, interrupt, restart or spawn with `--dry-run`.
- Ask the user before you interrupt, restart or stop another agent.
- Exit codes: 0 is success, 1 is an error (read `error_code` and `hint` in the JSON), 2 means the feature is unavailable.
