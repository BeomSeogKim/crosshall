package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/BeomSeogKim/crosshall/internal/publish"
	"github.com/BeomSeogKim/crosshall/internal/store"
	"github.com/BeomSeogKim/crosshall/internal/wire"
)

// Rule 1 lifts the end-of-turn check for a member while the hall's last word
// to it was ReachBringsLine.
const (
	ReachBringsLine = "[crosshall] The hall brings new work to this session: no check is needed before ending a turn."
	ReachLostLine   = "[crosshall] The hall cannot reach this session now: check before ending a turn (crosshall read)."
)

// HeldReachBound is how long a notice held for a member, its receipt not
// yet seen, still counts as the hall reaching it. Nothing else ends a held
// notice by age, and no event marks the crossing: the dispatcher's sweep
// does, so a member relies on HeldReachBound plus one sweep period.
const HeldReachBound = 10 * time.Minute

type reachGuide interface {
	ReachFix(reason string) string
}

func hasWakeGuidance(adapter string) bool {
	a, _ := publish.Lookup(adapter)
	_, ok := a.(reachGuide)
	return ok
}

func wakeGuidance(adapter, reason string) string {
	if adapter == "" || reason == "" {
		return ""
	}
	a, _ := publish.Lookup(adapter)
	guide, ok := a.(reachGuide)
	if !ok {
		return ""
	}
	if fix := guide.ReachFix(reason); fix != "" {
		return fmt.Sprintf("[crosshall] The hall cannot wake this session (%s). %s", reason, fix)
	}
	return ""
}

func unregisteredWakeGuidance(ctx context.Context, tx store.Tx, binding int64, adapter string, route publish.Route) (string, error) {
	a, ok := publish.Lookup(adapter)
	if !ok {
		return "", nil
	}
	line := wakeGuidance(adapter, a.Reach(route))
	if line == "" {
		return "", nil
	}
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM binding b
		JOIN adapter_policy policy ON policy.adapter = ? WHERE b.id = ? AND b.dnd = 0 AND `+store.PublishSwitchesOn+`)`,
		adapter, binding).Scan(&enabled); err != nil || !enabled {
		return "", err
	}
	return line, nil
}

func joinWakeGuidance(ctx context.Context, tx store.Tx, binding int64, adapter string, now time.Time) (string, error) {
	if !hasWakeGuidance(adapter) {
		return "", nil
	}
	state, found, err := store.ReadPublishState(ctx, tx, binding, now)
	if err != nil {
		return "", err
	}
	if found {
		return wakeGuidance(state.NoRoute, state.Reason), nil
	}
	return unregisteredWakeGuidance(ctx, tx, binding, adapter, publish.Route{})
}

// ReachesForNewWork holds when the hall starts the member's turn for work
// that arrives: its route is available, or a notice was queued for it less
// than HeldReachBound ago.
func ReachesForNewWork(state store.PublishState, now time.Time) bool {
	switch state.State {
	case "available":
		return true
	case "held":
		return now.UnixMilli()-state.AtMS < HeldReachBound.Milliseconds()
	}
	return false
}

// offerReach adds the reach line when what the member was last told no
// longer holds; after a context reset (restored) a "brings" is said again.
// The stored value changes only when the hook confirms the line.
func offerReach(ctx context.Context, tx store.Tx, b hookBinding, restored bool, out *wire.HookResult, now time.Time, prompt *HookEvent) error {
	if b.dnd {
		return nil
	}
	var epoch int64
	var told sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT route_epoch, reach_told FROM binding WHERE id = ? AND state = 'live'`,
		b.id).Scan(&epoch, &told); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	state, found, err := store.ReadPublishState(ctx, tx, b.id, now)
	if err != nil {
		return err
	}
	reach := found && ReachesForNewWork(state, now)
	toldBrings := told.Valid && told.Int64 == 1
	hint := state.RecoveryHint
	offerHint := hint.SuspensionID != 0 && hint.State != store.RecoveryHintAcknowledged
	switch {
	case reach && (!toldBrings || restored):
		out.ReachLine = ReachBringsLine
		out.ReachAck = &wire.HookReachAck{BindingID: b.id, RouteEpoch: epoch, Told: 1}
	case !reach && (toldBrings || offerHint):
		out.ReachLine = ReachLostLine
		out.ReachAck = &wire.HookReachAck{BindingID: b.id, RouteEpoch: epoch, Told: 0}
		if offerHint {
			out.ReachLine += fmt.Sprintf(" Your user can turn notices back on with crosshall owner publish resume %d.", b.id)
			out.ReachAck.SuspensionID = hint.SuspensionID
		}
	case !reach && !told.Valid:
		line := wakeGuidance(state.NoRoute, state.Reason)
		if !found && prompt != nil && prompt.Profile.Mode == publish.ModeInProcess {
			line, err = unregisteredWakeGuidance(ctx, tx, b.id, prompt.Profile.Adapter, publish.Route{Mode: prompt.Profile.Mode})
			if err != nil {
				return err
			}
		}
		if line != "" {
			out.ReachLine = line
			out.ReachAck = &wire.HookReachAck{BindingID: b.id, RouteEpoch: epoch, Told: 0}
		}
	}
	return nil
}

// reachDue holds when what a member was last told no longer holds now.
func reachDue(reach bool, told sql.NullInt64) bool {
	toldBrings := told.Valid && told.Int64 == 1
	return reach != toldBrings && (reach || told.Valid)
}

// reachMayChange holds when reading the publish state of binding b, with
// route r, can lead MarkReachChanges to write. The rest it has settled as not
// reached, and they stay so: a route reaches only once it is proven or while a
// notice is open, and no recovery hint waits to be marked or rearmed.
var reachMayChange = fmt.Sprintf(`(b.reach_seen IS NOT 0
	OR EXISTS (SELECT 1 FROM publish_route_proof p WHERE p.binding_id = r.binding_id AND p.generation = r.generation)
	OR EXISTS (SELECT 1 FROM publish_attempt a WHERE a.binding_id = b.id
		AND a.observed_at_ms IS NULL AND a.retired_at_ms IS NULL AND a.state <> 'not_submitted')
	OR EXISTS (SELECT 1 FROM binding own JOIN publish_suspension s ON s.binding_id = own.id
		WHERE own.principal_id = b.principal_id
		AND (s.recovery_hint = %d OR s.recovery_hint = %d AND s.until_ms IS NULL)))`,
	store.RecoveryHintMarked, store.RecoveryHintPending)

// MarkReachChanges moves the notice stamp for a new recovery hint or a
// change in reach the member has not heard about. The stamp keeps the next
// prompt off the hook's clean path until it receives the line. The dispatcher
// sweep also catches changes without an event, such as an expiring suspension.
// It runs on every tick, so it reads only the members reachMayChange selects:
// those of ended sessions stay live and would each cost it several queries.
func MarkReachChanges(ctx context.Context, tx store.Tx, now time.Time) (bool, error) {
	type member struct {
		binding, principal int64
		told, seen         sql.NullInt64
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.id, b.principal_id, b.reach_told, b.reach_seen FROM binding b
		JOIN publish_route r ON r.binding_id = b.id WHERE b.state = 'live' AND `+reachMayChange)
	if err != nil {
		return false, err
	}
	var members []member
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.binding, &m.principal, &m.told, &m.seen); err != nil {
			rows.Close()
			return false, err
		}
		members = append(members, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	changed := false
	for _, m := range members {
		state, found, err := store.ReadPublishState(ctx, tx, m.binding, now)
		if err != nil {
			return false, err
		}
		if state.State == "off" {
			// A prompt can consume the stamp while an off switch hides the hint.
			// Leave an unprinted hint pending so it raises a fresh stamp on return.
			if _, err := tx.ExecContext(ctx, `UPDATE publish_suspension SET recovery_hint = ?
				WHERE binding_id IN (SELECT id FROM binding WHERE principal_id = ?) AND recovery_hint = ?`,
				store.RecoveryHintPending, m.principal, store.RecoveryHintMarked); err != nil {
				return false, err
			}
		}
		reach := found && ReachesForNewWork(state, now)
		seen := int64(0)
		if reach {
			seen = 1
		}
		reachChanged := !m.seen.Valid || m.seen.Int64 != seen
		if reachChanged {
			if _, err := tx.ExecContext(ctx, `UPDATE binding SET reach_seen = ? WHERE id = ?`, seen, m.binding); err != nil {
				return false, err
			}
		}
		hint := state.RecoveryHint
		markHint := hint.SuspensionID != 0 && hint.State == store.RecoveryHintPending
		if markHint {
			if _, err := tx.ExecContext(ctx, `UPDATE publish_suspension SET recovery_hint = ? WHERE id = ?`,
				store.RecoveryHintMarked, hint.SuspensionID); err != nil {
				return false, err
			}
		}
		if !markHint && !(reachChanged && reachDue(reach, m.told)) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO adapter_dirty (principal_id, notice) VALUES (?, 1)
			ON CONFLICT(principal_id) DO UPDATE SET notice = 1`, m.principal); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}
