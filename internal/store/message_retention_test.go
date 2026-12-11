package store

import (
	"testing"
	"time"
)

// An upgraded hall gets the same 7-day message retention as a new one, and
// its pass deletes a finished thread, in chunks of whole threads, with every
// row that references it.
func TestMessageRetentionAppliesToAnUpgradedHall(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	older, err := openWithMigrations(ctx, root, migrations[:len(migrations)-1])
	if err != nil {
		t.Fatal(err)
	}
	seedAdapterLedger(t, older)
	if _, err := older.db.ExecContext(ctx, `INSERT INTO message(id, channel_id, sender_id, kind, audience_mode, body, created_at_ms)
		VALUES (3, 1, 1, 'note', 'explicit', 'old note', 30)`); err != nil {
		t.Fatal(err)
	}
	if err := older.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if n := db.count(t, `SELECT COUNT(*) FROM hall_retention WHERE message_ms = ? AND expired_through_id = 0`,
		(7 * 24 * time.Hour).Milliseconds()); n != 1 {
		t.Fatal("the upgraded hall has no 7-day message retention")
	}

	now := time.UnixMilli(1_900_000_000_000)
	run := func() []int64 {
		t.Helper()
		pass, err := db.StartRetention(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		pass.limit = 1
		var deleted []int64
		for done := false; !done; {
			before := pass.Result.Messages
			if done, err = db.RetentionChunk(ctx, pass); err != nil {
				t.Fatal(err)
			}
			if n := pass.Result.Messages - before; n > 0 {
				deleted = append(deleted, n)
			}
		}
		return deleted
	}
	// The request is still owed by the reader, and its answer is unread.
	if got := run(); len(got) != 1 || got[0] != 1 || db.count(t, `SELECT COUNT(*) FROM message`) != 2 {
		t.Fatalf("first pass deleted %v, want only the note", got)
	}
	if err := db.Update(ctx, func(tx Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE obligation SET state = 'declined', settled_at_ms = 40 WHERE principal_id = 2;
			UPDATE recipient SET picked_up_at_ms = 41 WHERE message_id = 2`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := run(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("second pass deleted %v, want the request and its answer in one chunk", got)
	}
	for _, table := range []string{"message", "recipient", "obligation", "receipt", "exchange", "budget_event"} {
		if n := db.count(t, `SELECT COUNT(*) FROM `+table); n != 0 {
			t.Fatalf("%d %s rows left", n, table)
		}
	}
	if n := db.count(t, `SELECT COUNT(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Fatalf("%d rows reference deleted rows", n)
	}
	if n := db.count(t, `SELECT expired_through_id FROM hall_retention`); n != 3 {
		t.Fatalf("expired through #%d, want #3", n)
	}
}
