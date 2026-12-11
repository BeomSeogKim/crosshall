package store

import "testing"

// A member departed by an earlier owner depart --ended becomes resumable, as
// after a clean end; one the owner departed by name, or one departed again
// since the sweep, stays as it was.
func TestEndedSweepMigrationMakesSweptMembersResumable(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	prior, err := openWithMigrations(ctx, root, migrations[:37])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prior.db.ExecContext(ctx, `
		INSERT INTO channel (id, name, created_at_ms) VALUES (1, 'dev', 1);
		INSERT INTO principal (id, kind, vendor, created_at_ms) VALUES (1, 'owner', 'owner', 1),
			(2, 'session', 'codex', 1), (3, 'session', 'claude', 1), (4, 'session', 'codex', 1);
		INSERT INTO binding (id, principal_id, channel_id, alias, state, joined_at_ms, departed_at_ms, departed_by_owner, owner_hook_fence_ms)
			VALUES (12, 2, 1, 'codex1', 'departed', 10, 1000, 1, 1000),
			       (13, 3, 1, 'claude1', 'departed', 10, 1000, 1, 1000),
			       (14, 4, 1, 'codex2', 'departed', 10, 2000, 1, 2000);
		INSERT INTO op (principal_id, op_key, scope, verb, payload_hash, result, at_ms) VALUES
			(1, 'sweep', 'owner:depart-ended', 'owner depart ended', 'h',
				'{"status":0,"code":"","data":{"departed":[{"binding_id":12,"channel":"dev","alias":"codex1","ended_at_ms":5},{"binding_id":14,"channel":"dev","alias":"codex2","ended_at_ms":5}]}}', 1000),
			(1, 'by-name', 'binding:13', 'owner depart', 'h',
				'{"status":0,"code":"","data":{"binding_id":13,"channel":"dev","alias":"claude1"}}', 1000);`); err != nil {
		t.Fatal(err)
	}
	if err := prior.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := openWithMigrations(ctx, root, migrations[:38])
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	for _, want := range []struct {
		id              int64
		byHook, byOwner bool
	}{{12, true, false}, {13, false, true}, {14, false, true}} {
		var byHook, byOwner bool
		if err := upgraded.db.QueryRowContext(ctx, `SELECT departed_by_hook, departed_by_owner FROM binding WHERE id = ?`, want.id).
			Scan(&byHook, &byOwner); err != nil {
			t.Fatal(err)
		}
		if byHook != want.byHook || byOwner != want.byOwner {
			t.Errorf("binding %d: by hook %v, by owner %v; want %v, %v", want.id, byHook, byOwner, want.byHook, want.byOwner)
		}
	}
}
