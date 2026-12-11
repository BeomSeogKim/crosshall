package domain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/BeomSeogKim/crosshall/internal/core"
	"github.com/BeomSeogKim/crosshall/internal/store"
)

const VerbOwnerRetention = "owner retention"

// Message retention limits, inclusive.
const (
	MinRetention = time.Hour
	MaxRetention = 3650 * 24 * time.Hour
)

// OwnerRetention shows or changes how long the hall keeps finished message
// threads. Action is empty to show, "set" with MS, or "off" to keep every
// message.
type OwnerRetention struct {
	Action string `json:"action,omitempty"`
	MS     int64  `json:"ms,omitempty"`
}

func (OwnerRetention) command()     {}
func (OwnerRetention) Verb() string { return VerbOwnerRetention }

// OwnerRetentionResult is the setting after the command. MS is zero when
// retention is off. ExpiredThrough is the largest message ID deleted so far.
type OwnerRetentionResult struct {
	Off            bool   `json:"off"`
	MS             int64  `json:"ms,omitempty"`
	Duration       string `json:"duration,omitempty"`
	Changed        bool   `json:"changed"`
	ExpiredThrough int64  `json:"expired_through,omitempty"`
}

// ParseRetention reads a retention period: a whole number of hours or days,
// like 12h, 3d or 30d.
func ParseRetention(s string) (time.Duration, error) {
	unit := time.Hour
	switch {
	case strings.HasSuffix(s, "d"):
		unit = 24 * time.Hour
	case !strings.HasSuffix(s, "h"):
		return 0, fmt.Errorf("retention %q is not a whole number of hours or days, like 12h, 3d or 30d", s)
	}
	digits := s[:len(s)-1]
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || digits == "" || strings.TrimLeft(digits, "0123456789") != "" {
		return 0, fmt.Errorf("retention %q is not a whole number of hours or days, like 12h, 3d or 30d", s)
	}
	if n > int64(MaxRetention/unit) {
		return 0, fmt.Errorf("retention %q is longer than %s; to keep every message, use crosshall owner retention off", s, FormatRetention(MaxRetention))
	}
	d := time.Duration(n) * unit
	if d < MinRetention {
		return 0, fmt.Errorf("retention %q is shorter than %s; to keep every message, use crosshall owner retention off", s, FormatRetention(MinRetention))
	}
	return d, nil
}

// FormatRetention writes a period in days when it is whole days, else hours.
func FormatRetention(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}
	return strconv.FormatInt(int64(d/time.Hour), 10) + "h"
}

func (s *Service) ownerRetention(ctx context.Context, tx store.Tx, caller core.Caller, req Request, cmd OwnerRetention, now time.Time) (core.Result, error) {
	if caller.Role != core.RoleOwner {
		return Refuse(core.CodeOwnerOnly, "only the owner can see or change message retention", "run it from the owner's own shell, not an agent session"), nil
	}
	var ms0 sql.NullInt64
	var out OwnerRetentionResult
	if err := tx.QueryRowContext(ctx, `SELECT message_ms, expired_through_id FROM hall_retention WHERE id = 1`).
		Scan(&ms0, &out.ExpiredThrough); err != nil {
		return core.Result{}, err
	}
	was := ms0.Int64
	if cmd.Action == "" {
		return OK(retentionResult(out, was))
	}
	var next int64
	switch cmd.Action {
	case "set":
		d := time.Duration(cmd.MS) * time.Millisecond
		if cmd.MS <= 0 || d%time.Hour != 0 || d < MinRetention || d > MaxRetention {
			return Fail(core.ExitUsage, "", fmt.Sprintf("message retention must be whole hours from %s to %s",
				FormatRetention(MinRetention), FormatRetention(MaxRetention)), "crosshall owner retention set 7d"), nil
		}
		next = cmd.MS
	case "off":
	default:
		return Fail(core.ExitUsage, "", fmt.Sprintf("unknown retention action %q", cmd.Action), "crosshall owner retention set <duration>|off"), nil
	}
	if req.OpKey == "" {
		return Fail(core.ExitUsage, "", "an operation key is required for this command", "run it through the crosshall command, which supplies the key"), nil
	}
	owner, err := ownerPrincipal(ctx, tx, now)
	if err != nil {
		return core.Result{}, err
	}
	const scope = "hall:retention"
	if r, found, err := replay(ctx, tx, owner, req.OpKey, scope, cmd); found || err != nil {
		return r, err
	}
	out = retentionResult(out, next)
	out.Changed = next != was
	if out.Changed {
		if _, err := tx.ExecContext(ctx, `UPDATE hall_retention SET message_ms = NULLIF(?, 0), changed_at_ms = ? WHERE id = 1`,
			next, ms(now)); err != nil {
			return core.Result{}, err
		}
		if err := audit(ctx, tx, "message_retention", scope, owner, cmd, now); err != nil {
			return core.Result{}, err
		}
	}
	r, err := OK(out)
	if err != nil {
		return core.Result{}, err
	}
	return r, record(ctx, tx, owner, req.OpKey, scope, cmd, r, now)
}

func retentionResult(out OwnerRetentionResult, msValue int64) OwnerRetentionResult {
	out.Off, out.MS, out.Duration = msValue == 0, msValue, ""
	if msValue != 0 {
		out.Duration = FormatRetention(time.Duration(msValue) * time.Millisecond)
	}
	return out
}

// expiredThrough is the largest message ID the retention pass deleted: a
// missing ID at or below it expired, since nothing else deletes messages.
func expiredThrough(ctx context.Context, tx store.Tx) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT expired_through_id FROM hall_retention WHERE id = 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// expiredRefusal tells a reader that message id expired, or returns nil when
// it never existed or still exists elsewhere.
func expiredRefusal(ctx context.Context, tx store.Tx, id int64) (*core.Result, error) {
	through, err := expiredThrough(ctx, tx)
	if err != nil || id > through {
		return nil, err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM message WHERE id = ?)`, id).Scan(&exists); err != nil || exists {
		return nil, err
	}
	r := Refuse(core.CodeNotFound,
		fmt.Sprintf("message #%d expired: the hall deleted it under its message retention setting", id),
		"crosshall log shows the messages the hall still keeps")
	return &r, nil
}
