package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Dicklesworthstone/ntm/internal/agentmail"
	"github.com/Dicklesworthstone/ntm/internal/state"
)

// noticeImportTimeout bounds one import run, every batch included.
const noticeImportTimeout = 2 * time.Minute

// agentMailToldBy maps the told_by names ntm stored in told_records (its Stop
// hook's and its idle nudge's) to the ones Agent Mail keeps. Any other name
// is sent as it is.
var agentMailToldBy = map[string]string{
	"stop_hook":  agentmail.ToldByNtmStopHook,
	"idle_nudge": agentmail.ToldByNtmIdleNudge,
}

func newAgentHookImportToldCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "import-told",
		Short: "Copy ntm's told records and mail snoozes into Agent Mail",
		Long: `Sends Agent Mail every message ntm's Stop hook or idle nudge already told an
agent about, and every mail snooze that hasn't ended, so Agent Mail doesn't tell
the agent again and keeps the snoozes. Agent Mail never overwrites a notice it
has, so running this again reports those records as skipped.

Prints "Imported N, skipped N, failed N." and one line per record Agent Mail
didn't save. Exits 1 when any record failed or Agent Mail can't be reached.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := openProcessStateStore()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), noticeImportTimeout)
			defer cancel()
			records, result, err := importToldRecordsWith(ctx, store, newAgentMailClient(""))
			if err != nil {
				return err
			}
			if mailJSONEnabled(cmd) {
				if err := encodeJSONResult(mailJSONWriter(cmd), result); err != nil {
					return err
				}
			} else {
				renderNoticeImport(cmd.OutOrStdout(), records, result)
			}
			if len(result.Failed) > 0 {
				return fmt.Errorf("agent mail didn't import %d of %d records", len(result.Failed), len(records))
			}
			return nil
		},
	}
}

// importToldRecords sends Agent Mail the told records and active mail snoozes
// in the store (see noticesToImport) and returns its answer.
func importToldRecords(ctx context.Context, store *state.Store, client *agentmail.Client) (*agentmail.NoticeImportResult, error) {
	_, result, err := importToldRecordsWith(ctx, store, client)
	return result, err
}

// importToldRecordsWith is importToldRecords that also returns the records it
// sent, which the failures' indexes point into.
func importToldRecordsWith(ctx context.Context, store *state.Store, client *agentmail.Client) ([]agentmail.NoticeImportRecord, *agentmail.NoticeImportResult, error) {
	told, err := store.ToldRecordsToImport()
	if err != nil {
		return nil, nil, err
	}
	snoozes, err := store.ActiveMailSnoozes(time.Now().UTC())
	if err != nil {
		return nil, nil, err
	}
	records := noticesToImport(told, snoozes)
	result, err := client.ImportNotices(ctx, records)
	if err != nil {
		return nil, nil, err
	}
	return records, result, nil
}

// toldImportTimeout bounds the import migration 019 waits for. It runs while
// the state store opens, so it is short; a timeout only delays 019.
const toldImportTimeout = 10 * time.Second

func init() {
	state.ToldImport = importToldRowsToAgentMail
}

// importToldRowsToAgentMail is state.ToldImport: it sends the rows migration
// 019 would drop to the configured Agent Mail.
func importToldRowsToAgentMail(ctx context.Context, rows state.ToldImportRows) error {
	return importToldRowsWith(ctx, newAgentMailClient(""), rows)
}

// importToldRowsWith sends the rows as Agent Mail records and returns an error
// unless Agent Mail saved or already had every one, so 019 waits otherwise.
func importToldRowsWith(ctx context.Context, client *agentmail.Client, rows state.ToldImportRows) error {
	ctx, cancel := context.WithTimeout(ctx, toldImportTimeout)
	defer cancel()
	records := noticesToImport(rows.Told, rows.Snoozes)
	result, err := client.ImportNotices(ctx, records)
	if err != nil {
		return err
	}
	if len(result.Failed) > 0 {
		return fmt.Errorf("agent mail didn't import %d of %d records (first: %s)",
			len(result.Failed), len(records), result.Failed[0].Reason)
	}
	return nil
}

// noticesToImport turns told records and snoozes into Agent Mail records, one
// per project, agent (without case) and message, in that order.
func noticesToImport(told []state.ToldRecord, snoozes []state.MailSnooze) []agentmail.NoticeImportRecord {
	type key struct {
		project, agent string
		message        int64
	}
	byKey := map[key]*agentmail.NoticeImportRecord{}
	recordFor := func(project, agent string, message int64) *agentmail.NoticeImportRecord {
		k := key{project, strings.ToLower(agent), message}
		if rec, ok := byKey[k]; ok {
			return rec
		}
		rec := &agentmail.NoticeImportRecord{ProjectKey: project, AgentName: agent, MessageID: message}
		byKey[k] = rec
		return rec
	}
	for _, t := range told {
		rec := recordFor(t.ProjectKey, t.AgentName, t.MessageID)
		toldAt := t.ToldAt.UTC()
		rec.ToldAt = &toldAt
		rec.ToldBy = cmp.Or(agentMailToldBy[t.ToldBy], t.ToldBy)
	}
	for _, s := range snoozes {
		until := s.Until.UTC()
		recordFor(s.ProjectKey, s.AgentName, s.MessageID).SnoozedUntil = &until
	}

	records := make([]agentmail.NoticeImportRecord, 0, len(byKey))
	for _, rec := range byKey {
		records = append(records, *rec)
	}
	slices.SortFunc(records, func(a, b agentmail.NoticeImportRecord) int {
		return cmp.Or(
			cmp.Compare(a.ProjectKey, b.ProjectKey),
			cmp.Compare(strings.ToLower(a.AgentName), strings.ToLower(b.AgentName)),
			cmp.Compare(a.MessageID, b.MessageID),
		)
	})
	return records
}

// renderNoticeImport prints the counts and one line per failed record.
func renderNoticeImport(w io.Writer, records []agentmail.NoticeImportRecord, result *agentmail.NoticeImportResult) {
	fmt.Fprintf(w, "Imported %d, skipped %d, failed %d.\n", result.Imported, result.Skipped, len(result.Failed))
	for _, failure := range result.Failed {
		if failure.Index < 0 || failure.Index >= len(records) {
			fmt.Fprintf(w, "record %d: %s\n", failure.Index, failure.Reason)
			continue
		}
		rec := records[failure.Index]
		fmt.Fprintf(w, "record %d (%s #%d): %s\n", failure.Index, rec.AgentName, rec.MessageID, failure.Reason)
	}
}
