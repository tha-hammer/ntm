package state

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// Loop 6, Behavior 2: every snooze must end in the future, checked in one
// place.
func TestValidateSnoozeUntil(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	for _, until := range []time.Time{now.Add(-time.Hour), now.Add(-time.Second), now} {
		if err := ValidateSnoozeUntil(until, now); !errors.Is(err, ErrSnoozeNotInFuture) {
			t.Errorf("ValidateSnoozeUntil(%v) = %v, want ErrSnoozeNotInFuture", until, err)
		}
	}
	for _, until := range []time.Time{now.Add(time.Second), now.Add(time.Hour)} {
		if err := ValidateSnoozeUntil(until, now); err != nil {
			t.Errorf("ValidateSnoozeUntil(%v) = %v, want nil", until, err)
		}
	}
	if ErrSnoozeNotInFuture.Error() != "snooze time must be in the future" {
		t.Errorf("error text = %q", ErrSnoozeNotInFuture)
	}
}

// Behavior 2 property: a snooze time is accepted exactly when it is after now.
func TestValidateSnoozeUntil_Property(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		until := now.Add(time.Duration(rapid.Int64Range(-3600, 3600).Draw(rt, "offset")) * time.Second)
		if got := ValidateSnoozeUntil(until, now) == nil; got != until.After(now) {
			rt.Fatalf("until %v: accepted %v, want %v", until, got, until.After(now))
		}
	})
}

// mailEvent stores an addressed mail notice like RecordMailNotice does, with
// the sender and subject in its details, and returns its cursor.
func mailEvent(t *testing.T, store *Store, ts time.Time, project, agent string, messageID int64, from, subject string) int64 {
	t.Helper()
	event := addressedStoredEvent(ts, project, agent, messageID)
	event.Details = fmt.Sprintf(`{"from":%q,"subject":%q,"message_id":%d}`, from, subject, messageID)
	expires := ts.Add(7 * 24 * time.Hour)
	event.ExpiresAt = &expires
	cursor, created, err := store.AppendAddressedAttentionEvent(event)
	if err != nil || !created {
		t.Fatalf("append mail event %d for %s: created %v, %v", messageID, agent, created, err)
	}
	return cursor
}

// setSnooze writes an item state straight to the store, as ntm's old mail
// snooze left it, for the one-time import's tests.
func setSnooze(t *testing.T, store *Store, cursor int64, state AttentionState, until *time.Time) {
	t.Helper()
	if err := store.UpsertAttentionItemState(&AttentionItemState{ItemKey: fmt.Sprintf("cursor:%d", cursor), State: state, SnoozedUntil: until}); err != nil {
		t.Fatal(err)
	}
}

// Loop 6, Behavior 9: a snooze can't outlast the 7 day retention.
func TestValidateSnoozeUntil_SevenDayLimit(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	if err := ValidateSnoozeUntil(now.Add(7*24*time.Hour), now); err != nil {
		t.Fatalf("exactly 7 days: %v", err)
	}
	err := ValidateSnoozeUntil(now.Add(7*24*time.Hour+time.Second), now)
	if !errors.Is(err, ErrSnoozeTooLong) || !strings.Contains(err.Error(), "at most 7 days ahead (until 2026-11-16T12:00:00Z)") {
		t.Fatalf("7 days and 1 second: %v", err)
	}
}

// Behavior 9 property: a snooze time is accepted exactly when it is after now
// and no more than 7 days ahead.
func TestValidateSnoozeUntil_LimitProperty(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	rapid.Check(t, func(rt *rapid.T) {
		until := now.Add(time.Duration(rapid.Int64Range(-24*3600, 9*24*3600).Draw(rt, "offset")) * time.Second)
		want := until.After(now) && !until.After(now.Add(7*24*time.Hour))
		if got := ValidateSnoozeUntil(until, now) == nil; got != want {
			rt.Fatalf("until %v: accepted %v, want %v", until, got, want)
		}
	})
}

func TestSnoozeAttentionItem(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	dismissed := now.Add(-time.Hour)
	item := AttentionItemState{ItemKey: "cursor:1", State: AttentionStateDismissed, DismissedAt: &dismissed, DismissedBy: "op"}
	until := now.Add(30 * time.Minute).In(time.FixedZone("EST", -5*3600))
	if err := SnoozeAttentionItem(&item, until, now); err != nil {
		t.Fatal(err)
	}
	if item.State != AttentionStateSnoozed || item.SnoozedUntil == nil || !item.SnoozedUntil.Equal(until) ||
		item.SnoozedUntil.Location() != time.UTC || item.DismissedAt != nil || item.DismissedBy != "" {
		t.Fatalf("item after snooze = %+v", item)
	}
	before := item
	if err := SnoozeAttentionItem(&item, now, now); !errors.Is(err, ErrSnoozeNotInFuture) {
		t.Fatalf("past snooze error = %v", err)
	}
	if item.SnoozedUntil != before.SnoozedUntil || item.State != before.State {
		t.Fatalf("a rejected snooze changed the item: %+v", item)
	}
}
