package domain

import (
	"strings"
	"testing"
	"time"

	"github.com/BeomSeogKim/crosshall/internal/core"
)

const day = 24 * time.Hour

func TestParseRetention(t *testing.T) {
	for in, want := range map[string]time.Duration{"12h": 12 * time.Hour, "1h": time.Hour, "3d": 3 * day, "30d": 30 * day, "3650d": 3650 * day} {
		if got, err := ParseRetention(in); err != nil || got != want {
			t.Errorf("ParseRetention(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "d", "0h", "0d", "30m", "1w", "-1d", "+1d", "1.5d", "abc", "3651d", "99999999999999999999d"} {
		if _, err := ParseRetention(in); err == nil {
			t.Errorf("ParseRetention(%q) took a nonsense value", in)
		}
	}
	if FormatRetention(36*time.Hour) != "36h" || FormatRetention(7*day) != "7d" {
		t.Fatal("FormatRetention")
	}
}

// Every hall starts at 7 days; the owner shows, shortens, lengthens and
// turns it off, and only the owner can.
func TestMessageRetentionDefaultsToSevenDaysAndTheOwnerSetsIt(t *testing.T) {
	f, a, _, _ := channel3(t)
	show := func() OwnerRetentionResult {
		t.Helper()
		return decode[OwnerRetentionResult](t, f.owner(OwnerRetention{}, ""))
	}
	if got := show(); got.Off || got.Duration != "7d" || got.MS != (7*day).Milliseconds() {
		t.Fatalf("default %+v, want 7d", got)
	}
	set := decode[OwnerRetentionResult](t, f.owner(OwnerRetention{Action: "set", MS: (3 * day).Milliseconds()}, "s1"))
	if !set.Changed || set.Duration != "3d" || show().Duration != "3d" {
		t.Fatalf("set 3d: %+v, now %+v", set, show())
	}
	wantOK(t, f.owner(OwnerRetention{Action: "set", MS: (12 * time.Hour).Milliseconds()}, "s2"))
	if got := show(); got.Duration != "12h" {
		t.Fatalf("set 12h: %+v", got)
	}
	off := decode[OwnerRetentionResult](t, f.owner(OwnerRetention{Action: "off"}, "s3"))
	if !off.Changed || !off.Off || !show().Off {
		t.Fatalf("off: %+v", off)
	}
	wantCode(t, f.owner(OwnerRetention{Action: "set", MS: time.Minute.Milliseconds()}, "s4"), core.ExitUsage, "")
	wantCode(t, f.owner(OwnerRetention{Action: "set", MS: (90 * time.Minute).Milliseconds()}, "s5"), core.ExitUsage, "")
	wantCode(t, f.run(a, OwnerRetention{}, ""), core.ExitRefused, core.CodeOwnerOnly)
	wantCode(t, f.run(a, OwnerRetention{Action: "off"}, "m1"), core.ExitRefused, core.CodeOwnerOnly)
	if got := f.count(`SELECT COUNT(*) FROM event WHERE kind = 'message_retention'`); got != 3 {
		t.Fatalf("%d audit events, want 3", got)
	}
}

func (f *fixture) readIDs(s session, ids ...int64) {
	f.t.Helper()
	wantOK(f.t, f.run(s, Read{IDs: ids}, ""))
}

func (f *fixture) exists(id int64) bool {
	f.t.Helper()
	return f.count(`SELECT COUNT(*) FROM message WHERE id = ?`, id) == 1
}

func (f *fixture) foreignKeysHold() {
	f.t.Helper()
	rows, err := f.db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		var table string
		var rowid, parent, fk any
		_ = rows.Scan(&table, &rowid, &parent, &fk)
		f.t.Fatalf("a row of %s references a deleted row", table)
	}
}

// A finished thread older than the cut goes with every row that references
// it. A request still open, an owed reply (more time), a message a live
// member has not read and anything newer than the cut stay.
func TestMessageRetentionDeletesFinishedThreadsAndKeepsUnfinishedOnes(t *testing.T) {
	f, a, b, c := channel3(t)
	step := func() { f.now = f.now.Add(time.Minute) }

	note := decode[NoteResult](t, f.run(a, Note{To: []string{"tax"}, Body: "read note"}, "")).ID
	f.readIDs(b, note)
	step()
	done := decode[AskResult](t, f.ask(a, Ask{To: []string{"tax"}, Body: "finished", New: true}, "")).ID
	doneReply := decode[ReplyResult](t, f.reply(b, Reply{To: done, Body: "answer"}, "")).ID
	f.readIDs(a, doneReply)
	step()
	open := decode[AskResult](t, f.ask(a, Ask{To: []string{"a11y"}, Body: "open", New: true}, "")).ID
	f.readIDs(c, open)
	step()
	owed := decode[AskResult](t, f.ask(a, Ask{To: []string{"tax"}, Body: "owed", New: true}, "")).ID
	f.readIDs(b, owed)
	more := decode[ReplyResult](t, f.reply(b, Reply{To: owed, Body: "later", Outcome: OutcomeMoreTime}, "")).ID
	f.readIDs(a, more)
	step()
	unread := decode[NoteResult](t, f.run(a, Note{To: []string{"tax"}, Body: "unread"}, "")).ID
	step()
	unreadAnswer := decode[AskResult](t, f.ask(a, Ask{To: []string{"tax"}, Body: "answer unread", New: true}, "")).ID
	f.readIDs(b, unreadAnswer)
	wantOK(t, f.reply(b, Reply{To: unreadAnswer, Body: "answer nobody read"}, ""))

	// Seven days later, less a day: nothing is old enough.
	f.now = f.now.Add(6 * day)
	f.prune()
	if !f.exists(note) || !f.exists(done) {
		t.Fatal("a thread inside the retention period was deleted")
	}
	step()
	fresh := decode[NoteResult](t, f.run(a, Note{To: []string{"tax"}, Body: "fresh"}, "")).ID
	f.readIDs(b, fresh)

	f.now = f.now.Add(3 * day)
	f.prune()
	for _, id := range []int64{note, done, doneReply} {
		if f.exists(id) {
			t.Fatalf("finished #%d past the cut was kept", id)
		}
	}
	for name, id := range map[string]int64{"open request": open, "owed reply": owed, "more time": more,
		"unread note": unread, "unread answer's request": unreadAnswer, "fresh note": fresh} {
		if !f.exists(id) {
			t.Fatalf("the %s #%d was deleted", name, id)
		}
	}
	for _, table := range []string{"recipient", "receipt", "obligation", "pickup_receipt_item"} {
		if n := f.count(`SELECT COUNT(*) FROM `+table+` WHERE message_id IN (?, ?, ?)`, note, done, doneReply); n != 0 {
			t.Fatalf("%d %s rows of deleted messages are left", n, table)
		}
	}
	if n := f.count(`SELECT COUNT(*) FROM exchange WHERE root_message_id = ?`, done); n != 0 {
		t.Fatal("the deleted thread's exchange is left")
	}
	if n := f.count(`SELECT COUNT(*) FROM budget_event WHERE message_id IN (?, ?, ?)`, note, done, doneReply); n != 0 {
		t.Fatal("budget events of deleted messages are left")
	}
	f.foreignKeysHold()

	// The reader is told plainly that the message expired, and the log says
	// that older history is gone.
	r := f.run(a, Read{IDs: []int64{done}}, "")
	wantCode(t, r, core.ExitRefused, core.CodeNotFound)
	if !strings.Contains(string(r.Data), "expired") {
		t.Fatalf("read of a deleted message: %q", string(r.Data))
	}
	if r := f.run(a, Read{IDs: []int64{fresh + 1000}}, ""); strings.Contains(string(r.Data), "expired") {
		t.Fatalf("a message that never existed expired: %q", string(r.Data))
	}
	log := decode[LogResult](t, f.run(a, Log{}, ""))
	if log.ExpiredThrough != doneReply {
		t.Fatalf("log expired through #%d, want #%d", log.ExpiredThrough, doneReply)
	}
	if log := decode[LogResult](t, f.run(a, Log{Since: &doneReply}, "")); log.ExpiredThrough != 0 {
		t.Fatalf("a page after the expired history noted it: %+v", log)
	}
}

// A handoff opened from a request is part of that request's thread: while
// the handoff is open the whole thread stays, and once both are finished
// they go together.
func TestMessageRetentionKeepsAHandoffWithItsParent(t *testing.T) {
	f, a, b, c := channel3(t)
	parent := decode[AskResult](t, f.ask(a, Ask{To: []string{"tax"}, Body: "parent", New: true}, "")).ID
	f.readIDs(b, parent)
	f.now = f.now.Add(time.Minute)
	child := decode[AskResult](t, f.ask(b, Ask{To: []string{"a11y"}, Body: "handoff", New: true, Re: parent}, ""))
	if child.ParentRequestID != parent {
		t.Fatalf("the handoff is not linked: %+v", child)
	}
	f.readIDs(c, child.ID)

	f.now = f.now.Add(10 * day)
	f.prune()
	if !f.exists(parent) || !f.exists(child.ID) {
		t.Fatal("an unfinished thread was deleted")
	}

	childReply := decode[ReplyResult](t, f.reply(c, Reply{To: child.ID, Body: "done"}, "")).ID
	f.readIDs(b, childReply)
	f.now = f.now.Add(10 * day)
	f.prune()
	if !f.exists(parent) || !f.exists(child.ID) {
		t.Fatal("a handoff went while its parent request is still open")
	}

	parentReply := decode[ReplyResult](t, f.reply(b, Reply{To: parent, Body: "done too"}, "")).ID
	f.readIDs(a, parentReply)
	f.now = f.now.Add(10 * day)
	f.prune()
	for _, id := range []int64{parent, child.ID, childReply, parentReply} {
		if f.exists(id) {
			t.Fatalf("#%d of the finished thread was kept", id)
		}
	}
	f.foreignKeysHold()
}

// A message only a departed member has not read is finished; with
// retention off, nothing is deleted at any age.
func TestMessageRetentionOffKeepsEverythingAndDepartedReadersDoNotHold(t *testing.T) {
	f, a, _, _ := channel3(t)
	note := decode[NoteResult](t, f.run(a, Note{To: []string{"tax"}, Body: "never read"}, "")).ID
	if _, err := f.db.Exec(`UPDATE binding SET state = 'departed' WHERE alias = 'tax'`); err != nil {
		t.Fatal(err)
	}
	wantOK(t, f.owner(OwnerRetention{Action: "off"}, "off"))
	f.now = f.now.Add(400 * day)
	f.prune()
	if !f.exists(note) {
		t.Fatal("retention off deleted a message")
	}
	wantOK(t, f.owner(OwnerRetention{Action: "set", MS: (30 * day).Milliseconds()}, "on"))
	f.prune()
	if f.exists(note) {
		t.Fatal("a note only a departed member had not read was kept")
	}
	f.foreignKeysHold()
}
