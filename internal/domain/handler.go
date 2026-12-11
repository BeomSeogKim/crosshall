package domain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/BeomSeogKim/crosshall/internal/core"
	"github.com/BeomSeogKim/crosshall/internal/store"
)

// Service implements Handler over the schema version 1 tables.
type Service struct {
	Clock core.Clock
	// RestoreKey rotates a member's keys in the current transaction. False means
	// the replacement was already used by a principal.
	RestoreKey func(context.Context, store.Tx, int64, string, string, time.Time) (bool, error)
	// LaunchAlive reports whether a bound adapter launch still runs, and
	// LaunchProcess names the process a launch reference belongs to; nil
	// LaunchAlive means no launch is known to run.
	LaunchAlive        func(ref string, startedHookAtMS int64) bool
	LaunchProcess      func(ref string) (string, bool)
	LaunchPIDNamespace func() string
	// ProcessGone reports proof that a process (PID and start identity)
	// no longer runs; nil proves nothing.
	ProcessGone   func(pid, identity int64) bool
	ProcessAlive  func(pid, identity int64) bool
	HasPromptLine func(adapter, revision string) bool
	HasSessionEnd func(adapter, revision string) bool
	// LeafReceipts reads the roster receipts a session key's member
	// directory holds and has not sent yet (the cursor and the rules one),
	// if the directory is the registered one (file identity) and carries
	// the committed generation; otherwise none.
	LeafReceipts func(vendor, key, fileID, generation string, membership ...core.Membership) (cursor, rules uint64)

	waits waitPresence
}

var _ Handler = (*Service)(nil)

// Handle runs one command inside the caller's transaction. A refusal is a
// result, not an error; an error means the transaction must be rolled back.
func (s *Service) Handle(ctx context.Context, tx store.Tx, caller core.Caller, req Request) (core.Result, error) {
	if cmd, ok := req.Command.(Wait); ok {
		return s.waitSnapshot(ctx, tx, caller, cmd, req.Linked, req.OpKey, s.now())
	}
	now := s.now()
	returnedAs, err := s.returnByHost(ctx, tx, &caller, req, now)
	if err != nil {
		return core.Result{}, err
	}
	switch req.Command.(type) {
	case Join, HookEnroll, HookEvent, HookRoute: // a join records its host itself; hooks name none
	default:
		if caller.Role == core.RoleMember && caller.PrincipalID != nil {
			if err := s.noteHost(ctx, tx, *caller.PrincipalID, req.Host, now); err != nil {
				return core.Result{}, err
			}
		}
	}
	result, err := s.handleCommand(ctx, tx, caller, req, now)
	if err != nil {
		return core.Result{}, err
	}
	if result, err = withMemberOutput(ctx, tx, caller, req, result, now); err != nil {
		return core.Result{}, err
	}
	if caller.Role == core.RoleOwner && req.OwnerAlerts {
		result.OwnerAlerts = bestEffortOwnerAlerts(ctx, tx, now)
	}
	return withReturnedAlias(result, returnedAs)
}

func (s *Service) handleCommand(ctx context.Context, tx store.Tx, caller core.Caller, req Request, now time.Time) (core.Result, error) {
	switch cmd := req.Command.(type) {
	// adapter-domain
	case HookEnroll:
		return s.hookEnroll(ctx, tx, caller, req, cmd, now)
	case HookEvent:
		return s.hookEvent(ctx, tx, caller, req, cmd, now)
	case HookRoute:
		return s.hookRoute(ctx, tx, caller, req, cmd, now)
	// end adapter-domain
	// owner-views
	case OwnerWho:
		return s.ownerWho(ctx, tx, caller, now)
	case OwnerOwed:
		return s.ownerOwed(ctx, tx, caller, now)
	case OwnerDepart:
		return s.ownerDepart(ctx, tx, caller, req, cmd, now)
	case OwnerDepartEnded:
		return s.ownerDepartEnded(ctx, tx, caller, req, cmd, now)
	case OwnerTakeover:
		return s.ownerTakeover(ctx, tx, caller, req, cmd, now)
	case OwnerLog:
		return s.ownerLog(ctx, tx, caller, cmd)
	case ChannelDefault:
		return s.channelDefault(ctx, tx, caller, req, cmd, now)
	case ChannelAuto:
		return s.channelAuto(ctx, tx, caller, req, cmd, now)
	case OwnerRetention:
		return s.ownerRetention(ctx, tx, caller, req, cmd, now)
	// end owner-views
	case AdapterEvidence: // adapter-claude
		return s.adapterEvidence(ctx, tx, caller, req, cmd, now)
	case AdapterSet:
		return s.adapterSet(ctx, tx, caller, req, cmd, now)
	case Publish:
		return s.publish(ctx, tx, caller, req, cmd, now)
	case OwnerPublish:
		return s.ownerPublish(ctx, tx, caller, req, cmd, now)
	// read-ledger
	case Read:
		return s.read(ctx, tx, caller, req, cmd, now)
	case Inbox:
		return s.inbox(ctx, tx, caller, now)
	case Waiting:
		return s.waiting(ctx, tx, caller, now)
	case Status:
		return s.status(ctx, tx, caller, now)
	case OwnerStatus:
		return s.ownerStatus(ctx, tx, caller, cmd, now)
	case Cancel:
		return s.cancel(ctx, tx, caller, req, cmd, now)
	case BudgetGrant:
		return s.grantBudget(ctx, tx, caller, req, cmd, now)
	case BudgetPolicy:
		return s.budgetPolicy(ctx, tx, caller, req, cmd)
		// end read-ledger
	case LinkEnroll:
		return s.linkEnroll(ctx, tx, caller, req, cmd, now)
	case LinkHall:
		return s.linkHall(ctx, tx, caller)
	case LinkProve:
		return s.linkProve(ctx, tx, caller, cmd)
	case LinkVerify:
		return s.linkVerify(ctx, tx, caller, cmd)
	case LinkEvents:
		return s.linkEvents(ctx, tx, caller, cmd, now)
	case LinkAck:
		return s.linkAck(ctx, tx, caller, cmd, now)
	case LinkFact:
		return s.linkFact(ctx, tx, caller, cmd, now)
	case LinkWritten:
		return s.linkWritten(ctx, tx, caller, cmd, now)
	case LinkWakeReady:
		return s.linkWakeReady(ctx, tx, caller, cmd, now)
	case LinkWakeResult:
		return s.linkWakeResult(ctx, tx, caller, cmd, now)
	case CreateChannel:
		return s.createChannel(ctx, tx, caller, req, cmd, now)
	case Restore:
		return s.restore(ctx, tx, caller, req, cmd, now)
	case Join:
		return s.join(ctx, tx, caller, req, cmd, now)
	case Who:
		return s.who(ctx, tx, caller, req, now)
	// ask-reply
	case Ask:
		return s.ask(ctx, tx, caller, req, cmd, now)
	case Reply:
		return s.reply(ctx, tx, caller, req, cmd, now)
		// end ask-reply
	// note-log
	case Note:
		return s.note(ctx, tx, caller, req, cmd, now)
	case Log:
		return s.log(ctx, tx, caller, cmd, now)
	case Leave:
		return s.leave(ctx, tx, caller, req, cmd, now)
	case Focus:
		return s.focus(ctx, tx, caller, req, cmd, now)
		// end note-log
	case Retry:
		return retryAtHome(), nil
	}
	return core.Result{}, fmt.Errorf("domain: unsupported command %T", req.Command)
}

func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

func ms(t time.Time) int64 { return t.UnixMilli() }

// --- operation keys -------------------------------------------------------

// payloadHash fingerprints the verb and every semantic argument.
func payloadHash(cmd Command) (string, error) {
	if n, ok := cmd.(interface{ normalized() Command }); ok {
		cmd = n.normalized()
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(cmd.Verb()+"\x00"), raw...))
	return hex.EncodeToString(sum[:]), nil
}

// replay looks up (principal, key). It returns the stored result when scope
// and payload match, a key_conflict refusal when they do not, or found=false.
func replay(ctx context.Context, tx store.Tx, principal int64, key, scope string, cmd Command) (core.Result, bool, error) {
	if key == "" {
		return core.Result{}, false, nil
	}
	hash, err := payloadHash(cmd)
	if err != nil {
		return core.Result{}, false, err
	}
	var gotScope, gotVerb, gotHash, stored string
	err = tx.QueryRowContext(ctx,
		`SELECT scope, verb, payload_hash, result FROM op WHERE principal_id = ? AND op_key = ?`,
		principal, key).Scan(&gotScope, &gotVerb, &gotHash, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Result{}, false, nil
	}
	if err != nil {
		return core.Result{}, false, err
	}
	if gotScope != scope || gotVerb != cmd.Verb() || gotHash != hash {
		return Refuse(core.CodeKeyConflict,
			"this operation key was already used for a different command",
			"retry the original command, or drop --key to send a new one"), true, nil
	}
	var r core.Result
	if err := json.Unmarshal([]byte(stored), &r); err != nil {
		return core.Result{}, false, fmt.Errorf("domain: stored result for key: %w", err)
	}
	return r, true, nil
}

func record(ctx context.Context, tx store.Tx, principal int64, key, scope string, cmd Command, r core.Result, now time.Time) error {
	if key == "" {
		return nil
	}
	hash, err := payloadHash(cmd)
	if err != nil {
		return err
	}
	stored, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO op (principal_id, op_key, scope, verb, payload_hash, result, at_ms) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		principal, key, scope, cmd.Verb(), hash, string(stored), ms(now))
	return err
}

func audit(ctx context.Context, tx store.Tx, kind, subject string, actor int64, detail any, now time.Time) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO event (kind, subject, actor_id, detail, at_ms) VALUES (?, ?, ?, ?, ?)`,
		kind, subject, actor, string(raw), ms(now))
	return err
}

func observe(ctx context.Context, tx store.Tx, principal int64, now time.Time) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO observation (principal_id, kind, origin, source, observed_at_ms) VALUES (?, 'command', 'unknown', 'cli', ?)`,
		principal, ms(now))
	return err
}

// --- owner channel create -------------------------------------------------

// ownerPrincipal returns the single owner principal, creating it on first use.
func ownerPrincipal(ctx context.Context, tx store.Tx, now time.Time) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM principal WHERE kind = 'owner' ORDER BY id LIMIT 1`).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO principal (kind, vendor, created_at_ms) VALUES ('owner', 'owner', ?)`, ms(now))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Service) createChannel(ctx context.Context, tx store.Tx, caller core.Caller, req Request, cmd CreateChannel, now time.Time) (core.Result, error) {
	if caller.Role != core.RoleOwner {
		return Refuse(core.CodeOwnerOnly, "only the owner creates channels",
			"run `crosshall owner channel create` from your own shell"), nil
	}
	if !ValidName(cmd.Name) {
		return Fail(core.ExitUsage, "", fmt.Sprintf("invalid channel name %q", cmd.Name), "crosshall owner channel create <name>, with letters, digits and hyphens"), nil
	}
	if msg := ValidText("topic", cmd.Topic); msg != "" {
		return Fail(core.ExitUsage, "", msg, "crosshall help"), nil
	}
	owner, err := ownerPrincipal(ctx, tx, now)
	if err != nil {
		return core.Result{}, err
	}
	scope := "channel:" + cmd.Name
	if r, found, err := replay(ctx, tx, owner, req.OpKey, scope, cmd); err != nil || found {
		return r, err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM channel WHERE name = ?`, cmd.Name).Scan(&exists); err != nil {
		return core.Result{}, err
	}
	if exists > 0 {
		return Refuse(core.CodeChannelExists, fmt.Sprintf("#%s already exists", cmd.Name), "crosshall owner who --all"), nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO channel (name, topic, state, created_at_ms) VALUES (?, ?, 'active', ?)`,
		cmd.Name, cmd.Topic, ms(now)); err != nil {
		return core.Result{}, err
	}
	if err := audit(ctx, tx, "channel_created", "channel:"+cmd.Name, owner, cmd, now); err != nil {
		return core.Result{}, err
	}
	r, err := OK(ChannelResult{Channel: cmd.Name, Topic: cmd.Topic, PoolIgnored: cmd.Pool != nil})
	if err != nil {
		return core.Result{}, err
	}
	return r, record(ctx, tx, owner, req.OpKey, scope, cmd, r, now)
}

// --- join -------------------------------------------------------------------

type channelRow struct {
	id          int64
	name, topic string
	state       string
}

func channelByName(ctx context.Context, tx store.Tx, name string) (channelRow, bool, error) {
	var c channelRow
	err := tx.QueryRowContext(ctx, `SELECT id, name, topic, state FROM channel WHERE name = ?`, name).
		Scan(&c.id, &c.name, &c.topic, &c.state)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

func (s *Service) join(ctx context.Context, tx store.Tx, caller core.Caller, req Request, cmd Join, now time.Time) (core.Result, error) {
	if caller.Role == core.RoleOwner {
		return Refuse(core.CodeOwnerOnly, "the owner seat is not available yet", "crosshall owner who --all"), nil
	}
	if cmd.Channel == "" && cmd.RepoRoot == "" {
		return Fail(core.ExitUsage, "", "name the channel to join: crosshall join <channel>", "crosshall join <channel>"), nil
	}
	if cmd.RepoRoot != "" && (cmd.Channel != "" || !validRepoRoot(cmd.RepoRoot)) {
		return Fail(core.ExitUsage, "", "join accepts a channel or one absolute repository root", "crosshall join <channel> --as <alias>"), nil
	}
	if cmd.Move && cmd.Channel == "" {
		return Fail(core.ExitUsage, "", "--move needs an explicit channel", "crosshall join <channel> --move"), nil
	}
	if msg := ValidText("focus", cmd.Focus); msg != "" {
		return Fail(core.ExitUsage, "", msg, "crosshall join <channel> --as <alias>"), nil
	}
	if cmd.Alias == "owner" {
		hint := "crosshall join"
		if cmd.Channel != "" {
			hint += " " + cmd.Channel
		}
		return Refuse(core.CodeAliasTaken, "@owner is reserved", hint+" --as <alias>"), nil
	}
	var principal int64
	if caller.PrincipalID != nil {
		principal = *caller.PrincipalID
	}
	if r, found, err := ReplayMembershipChange(ctx, tx, principal, req.OpKey, cmd); found || err != nil {
		return r, err
	}
	if cmd.Takeover {
		if cmd.Channel == "" || cmd.Move {
			return Fail(core.ExitUsage, "", "--takeover needs a channel and an alias, without --move", "crosshall join <channel> --as <alias> --takeover"), nil
		}
		ch, ok, err := channelByName(ctx, tx, cmd.Channel)
		if err != nil {
			return core.Result{}, err
		}
		if !ok {
			return s.unknownChannel(ctx, tx, cmd.Channel)
		}
		if ch.state != "active" {
			return Refuse(core.CodeArchived, fmt.Sprintf("#%s is archived", ch.name), "crosshall join <channel> with an active channel"), nil
		}
		r, joinAs, err := s.requestTakeover(ctx, tx, caller, req, ch, cmd, now)
		if err != nil || joinAs == 0 {
			return r, err
		}
		principal = joinAs
	}
	source, err := selectedMembership(ctx, tx, principal)
	if err != nil {
		return core.Result{}, err
	}
	var (
		ch    channelRow
		ok    bool
		scope string
	)
	if cmd.RepoRoot != "" {
		scope = "repo:" + cmd.RepoRoot
		if source.binding != 0 {
			ch, ok, err = channelByName(ctx, tx, source.channelName)
		} else {
			ch, ok, err = defaultChannel(ctx, tx, cmd.RepoRoot)
		}
	} else {
		ch, ok, err = channelByName(ctx, tx, cmd.Channel)
		scope = "channel:" + ch.name
	}
	if err != nil {
		return core.Result{}, err
	}
	if !ok {
		if cmd.RepoRoot != "" {
			return Refuse(core.CodeNotFound, "this repository has no default channel", "crosshall join <channel>"), nil
		}
		return s.unknownChannel(ctx, tx, cmd.Channel)
	}
	if ch.state != "active" {
		return Refuse(core.CodeArchived, fmt.Sprintf("#%s is archived", ch.name), "crosshall join <channel> with an active channel"), nil
	}

	crossing := source.binding != 0 && source.channel != ch.id
	if crossing && source.state == "live" && !cmd.Move {
		return Refuse(core.CodeOneChannel,
			fmt.Sprintf("this session is joined to #%s", source.channelName),
			fmt.Sprintf("crosshall join %s --move moves this session to #%s", ch.name, ch.name)), nil
	}

	var existing struct {
		id                  int64
		alias, state, focus string
		rosterAck           uint64
		hintAcked           bool
		hooked              bool // a hook joined it: only a rules receipt settles its rules
		departedByOwner     bool
	}
	if principal != 0 {
		err := tx.QueryRowContext(ctx,
			`SELECT id, alias, state, focus, roster_ack_seq, hint_acked, roster_baseline_seq IS NOT NULL, departed_by_owner
			FROM binding WHERE principal_id = ? AND channel_id = ?`, principal, ch.id).
			Scan(&existing.id, &existing.alias, &existing.state, &existing.focus, &existing.rosterAck,
				&existing.hintAcked, &existing.hooked, &existing.departedByOwner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return core.Result{}, err
		}
	}
	alias := cmd.Alias
	if existing.id != 0 && cmd.Alias != "" && cmd.Alias != existing.alias {
		// Only a departed member whose alias was taken while it was away may
		// come back under another one; its history follows the binding.
		reclaim := existing.state == "departed"
		if reclaim {
			if reclaim, err = aliasLive(ctx, tx, ch.id, existing.alias); err != nil {
				return core.Result{}, err
			}
		}
		if !reclaim {
			return Refuse(core.CodeAliasTaken,
				fmt.Sprintf("you are @%s in #%s; an alias cannot change", existing.alias, ch.name), "crosshall who"), nil
		}
	} else if existing.id != 0 {
		alias = existing.alias
	}
	restored := existing.id != 0 && existing.state == "live"
	if !restored {
		// A new binding, or a departed one coming back: the alias must be free.
		if alias == "" {
			alias, err = generateAlias(ctx, tx, ch.id, req.Vendor, now)
			if err != nil {
				return core.Result{}, err
			}
		} else if taken, err := aliasLive(ctx, tx, ch.id, alias); err != nil {
			return core.Result{}, err
		} else if taken && existing.departedByOwner && cmd.Alias == "" {
			alias, err = generateAlias(ctx, tx, ch.id, req.Vendor, now)
			if err != nil {
				return core.Result{}, err
			}
		} else if taken {
			taken := fmt.Sprintf("@%s is taken in #%s", alias, ch.name)
			if existing.id != 0 || crossing {
				command := "crosshall join " + ch.name
				if crossing && source.state == "live" {
					command += " --move"
				}
				offer, err := takeoverOffer(ctx, tx, ch, alias, req.Vendor)
				if err != nil {
					return core.Result{}, err
				}
				return Refuse(core.CodeAliasTaken, taken,
					fmt.Sprintf("Choose an unused alias, then rerun %s with --as set to that alias.", command)+offer), nil
			}
			// A key that has joined can no longer be restored, so a session
			// that lost its identity must not take the retry first.
			newMember := fmt.Sprintf("For a new member, crosshall join %s chooses an unused alias. ", ch.name)
			recover := "To recover the old membership, run crosshall whoami --full in this session and privately give its first vendor:key token only to the owner. " +
				"The owner runs crosshall owner who --all to find the old binding ID, then runs crosshall owner restore with that ID as its first argument and --new-key set to the token. " +
				"Joining under another alias makes this session's key ineligible for owner restore."
			offer, err := takeoverOffer(ctx, tx, ch, alias, req.Vendor)
			if err != nil {
				return core.Result{}, err
			}
			return Refuse(core.CodeAliasTaken, taken, newMember+recover+offer), nil
		}
	}
	var move *JoinMoveReceipt
	if crossing {
		var refusal *core.Result
		if move, refusal, err = prepareChannelMove(ctx, tx, source, now); err != nil || refusal != nil {
			return deref(refusal), err
		}
	}

	if principal == 0 {
		if req.Enroll == nil {
			return core.Result{}, errors.New("domain: first join without an enrollment link")
		}
		vendor := req.Vendor
		if vendor == "" {
			vendor = "unknown"
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO principal (kind, vendor, created_at_ms) VALUES ('session', ?, ?)`,
			vendor, ms(now))
		if err != nil {
			return core.Result{}, err
		}
		if principal, err = res.LastInsertId(); err != nil {
			return core.Result{}, err
		}
		if err := req.Enroll(ctx, tx, principal); err != nil {
			return core.Result{}, err
		}
	}

	focus := cmd.Focus
	switch {
	case existing.id == 0:
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO binding (principal_id, channel_id, alias, state, joined_at_ms, focus, focus_at_ms) VALUES (?, ?, ?, 'live', ?, ?, ?)`,
			principal, ch.id, alias, ms(now), focus, ms(now)); err != nil {
			return core.Result{}, err
		}
		if err := rosterChange(ctx, tx, ch.id, principal, "joined"); err != nil {
			return core.Result{}, err
		}
	case !restored:
		if focus == "" {
			focus = existing.focus
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE binding SET state = 'live', departed_at_ms = NULL, departed_by_hook = 0, departed_by_owner = 0,
			route_epoch = route_epoch + 1,
			owner_hook_fence_ms = CASE WHEN departed_by_owner = 1 THEN MAX(COALESCE(owner_hook_fence_ms, 0), ?)
				ELSE owner_hook_fence_ms END,
			alias = ?, joined_at_ms = ?, focus = ?, focus_at_ms = ? WHERE id = ?`,
			ms(now), alias, ms(now), focus, ms(now), existing.id); err != nil {
			return core.Result{}, err
		}
		if err := rosterChange(ctx, tx, ch.id, principal, "joined"); err != nil {
			return core.Result{}, err
		}
		if err := retirePublishRoute(ctx, tx, existing.id, "rejoined", now); err != nil {
			return core.Result{}, err
		}
	case focus != "" && focus != existing.focus:
		if _, err := tx.ExecContext(ctx,
			`UPDATE binding SET focus = ?, focus_at_ms = ? WHERE id = ?`, focus, ms(now), existing.id); err != nil {
			return core.Result{}, err
		}
		if err := rosterChange(ctx, tx, ch.id, principal, "focus"); err != nil {
			return core.Result{}, err
		}
	}
	if err := observe(ctx, tx, principal, now); err != nil {
		return core.Result{}, err
	}
	if !restored {
		if err := audit(ctx, tx, "joined", "channel:"+ch.name, principal, map[string]string{"alias": alias}, now); err != nil {
			return core.Result{}, err
		}
	}

	var bound *JoinLaunch
	if cmd.Launch != nil && cmd.Launch.AtMS >= ms(now)-joinLaunchAgeMS {
		if bound, err = s.bindJoinLaunch(ctx, tx, principal, *cmd.Launch, now); err != nil {
			return core.Result{}, err
		}
	}
	var membership core.Membership
	if err := tx.QueryRowContext(ctx, `SELECT binding_id, generation FROM member_selection WHERE principal_id = ?`, principal).
		Scan(&membership.BindingID, &membership.Generation); err != nil {
		return core.Result{}, err
	}
	if crossing {
		if source.ownerDeparted {
			source.ownerFence = sql.NullInt64{Int64: max(source.ownerFence.Int64, ms(now)), Valid: true}
		}
		if source.ownerFence.Valid {
			if _, err := tx.ExecContext(ctx, `UPDATE binding SET owner_hook_fence_ms = MAX(COALESCE(owner_hook_fence_ms, 0), ?) WHERE id = ?`,
				source.ownerFence.Int64, membership.BindingID); err != nil {
				return core.Result{}, err
			}
		}
		if err := movePublishState(ctx, tx, source.binding, membership.BindingID, now); err != nil {
			return core.Result{}, err
		}
	}
	seq, err := rosterSeq(ctx, tx, ch.id)
	if err != nil {
		return core.Result{}, err
	}
	out := JoinResult{Channel: ch.name, Topic: ch.topic, Alias: alias, Restored: restored, RosterSeq: seq, Launch: bound, Move: move}
	// The hint and the full roster repeat until a later command acknowledges
	// them; after that a re-join says "Already in", prints the rules only on
	// request and, of the roster, only what changed since the cursor. A
	// member a hook joined has the rules only once the receipt of printing
	// them was applied (hint_acked): a cursor alone may be an older
	// version's, left after a reply without rules.
	if !restored || !(existing.hintAcked || (!existing.hooked && req.Ack > 0)) {
		out.Hint, out.RulesGiven = Hint(alias, ch.name), true
		members, err := roster(ctx, tx, ch.id, principal, now)
		if err != nil {
			return core.Result{}, err
		}
		if len(members) > RosterCap {
			out.Omitted = len(members) - RosterCap
			members = members[:RosterCap]
		}
		out.Members = members
	} else {
		out.Hint = RepeatHint(alias, ch.name)
		if cmd.Rules {
			out.Hint, out.RulesGiven = RulesHint(alias, ch.name), true
		}
		changes, err := rosterChanges(ctx, tx, ch.id, effectiveAck(existing.rosterAck, req.Ack, seq), principal, now)
		if err != nil {
			return core.Result{}, err
		}
		out.Changes = changes
	}
	if _, out.AtNextPrompt, err = s.standby(ctx, tx, membership.BindingID, now); err != nil {
		return core.Result{}, err
	}
	if out.AtNextPrompt {
		out.Hint += "\n" + AtNextPromptJoin
	}
	if !restored {
		line, err := joinWakeGuidance(ctx, tx, membership.BindingID, req.Vendor, now)
		if err != nil {
			return core.Result{}, err
		}
		if line != "" {
			out.Hint += "\n" + line
		}
	}
	if err := s.noteHost(ctx, tx, principal, req.Host, now); err != nil {
		return core.Result{}, err
	}
	r, err := OK(out)
	if err != nil {
		return core.Result{}, err
	}
	r.Membership = &membership
	return r, record(ctx, tx, principal, req.OpKey, scope, cmd, r, now)
}

func (s *Service) unknownChannel(ctx context.Context, tx store.Tx, name string) (core.Result, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM channel WHERE state = 'active' ORDER BY name`)
	if err != nil {
		return core.Result{}, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return core.Result{}, err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return core.Result{}, err
	}
	msg := fmt.Sprintf("no channel #%s", name)
	hint := "ask the owner to create it: crosshall owner channel create " + name
	if len(names) > 0 {
		msg += "; channels: " + strings.Join(names, ", ")
		hint = "crosshall join " + closest(name, names)
	}
	return Refuse(core.CodeNotFound, msg, hint), nil
}

func aliasLive(ctx context.Context, tx store.Tx, channel int64, alias string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM binding WHERE channel_id = ? AND alias = ? AND state = 'live'`, channel, alias).Scan(&n)
	return n > 0, err
}

// resumeAliasHold is how long the alias of a member whose session ended is
// kept from generated aliases, so that the same conversation resumed within
// it (claude --resume, codex resume) comes back under its alias. A day covers
// the usual resume without letting generated numbers climb across a week of
// short sessions. An explicit join --as may still take it.
const resumeAliasHold = 24 * time.Hour

// generateAlias picks the first <vendor><n> that is neither live in the
// channel nor held for an ended member's resume: the selected membership of
// a session whose key can still come back, departed by a clean end (or the
// owner's sweep of ended sessions) within resumeAliasHold.
func generateAlias(ctx context.Context, tx store.Tx, channel int64, vendor string, now time.Time) (string, error) {
	base := strings.ToLower(vendor)
	if !ValidName(base) || base == "owner" {
		base = "member"
	}
	for n := 1; ; n++ {
		alias := fmt.Sprintf("%s%d", base, n)
		var taken bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM binding b WHERE b.channel_id = ?1 AND b.alias = ?2
			AND (b.state = 'live' OR (b.state = 'departed' AND b.departed_by_hook = 1 AND b.departed_at_ms >= ?3
				AND EXISTS (SELECT 1 FROM member_selection s WHERE s.principal_id = b.principal_id AND s.binding_id = b.id)
				AND EXISTS (SELECT 1 FROM principal_key k WHERE k.principal_id = b.principal_id AND k.state = 'live'))))`,
			channel, alias, ms(now.Add(-resumeAliasHold))).Scan(&taken)
		if err != nil || !taken {
			return alias, err
		}
	}
}

func rosterChange(ctx context.Context, tx store.Tx, channel, principal int64, field string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO roster_change (channel_id, seq, principal_id, field)
		 VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM roster_change WHERE channel_id = ?), ?, ?)`,
		channel, channel, principal, field)
	if err == nil && field == "joined" {
		// A member whose start line waits for company now has it.
		_, err = tx.ExecContext(ctx, `INSERT INTO adapter_dirty(principal_id, notice)
			SELECT principal_id, 1 FROM binding WHERE channel_id = ? AND principal_id <> ? AND state = 'live'
				AND roster_baseline_seq IS NOT NULL AND hint_acked = 0 AND start_line_seen = 0
			ON CONFLICT(principal_id) DO UPDATE SET notice = 1`, channel, principal)
	}
	if err == nil && field == "departed" {
		_, err = tx.ExecContext(ctx, `INSERT INTO adapter_dirty(principal_id, notice, reminder) VALUES (?, 1, 1)
			ON CONFLICT(principal_id) DO UPDATE SET notice = 1, reminder = 1`, principal)
	}
	return err
}

// --- who --------------------------------------------------------------------

func (s *Service) who(ctx context.Context, tx store.Tx, caller core.Caller, req Request, now time.Time) (core.Result, error) {
	if caller.Role != core.RoleMember || caller.PrincipalID == nil {
		return notEnrolled(), nil
	}
	var ch channelRow
	var hintAcked bool
	err := tx.QueryRowContext(ctx,
		`SELECT c.id, c.name, c.topic, c.state, b.hint_acked
		 FROM member_selection s JOIN binding b ON b.id = s.binding_id JOIN channel c ON c.id = b.channel_id
		 WHERE s.principal_id = ? AND b.state = 'live'`, *caller.PrincipalID).
		Scan(&ch.id, &ch.name, &ch.topic, &ch.state, &hintAcked)
	if errors.Is(err, sql.ErrNoRows) {
		return notEnrolled(), nil
	}
	if err != nil {
		return core.Result{}, err
	}
	if err := observe(ctx, tx, *caller.PrincipalID, now); err != nil {
		return core.Result{}, err
	}
	members, err := roster(ctx, tx, ch.id, *caller.PrincipalID, now)
	if err != nil {
		return core.Result{}, err
	}
	for i := range members {
		if members[i].Wake.Wake == WakeNotice {
			continue
		}
		running, err := s.waits.running(ctx, tx, members[i].binding, "", now)
		if err != nil {
			return core.Result{}, err
		}
		if running {
			members[i].Wake = Wake{Wake: WakeWait}
		}
	}
	seq, err := rosterSeq(ctx, tx, ch.id)
	if err != nil {
		return core.Result{}, err
	}
	// A who carries no hint, so it may not acknowledge the join output on the
	// caller's behalf: until the hint is acknowledged it returns no cursor.
	if !hintAcked && req.Ack == 0 {
		seq = 0
	}
	out := WhoResult{Channel: ch.name, Topic: ch.topic, Members: members, RosterSeq: seq}
	if req.Command.(Who).ExitTracking {
		out.ExitTracking, _, err = s.exitTracking(ctx, tx, *caller.PrincipalID)
		if err != nil {
			return core.Result{}, err
		}
	}
	return OK(out)
}

func notEnrolled() core.Result {
	return Fail(core.ExitNotEnrolled, core.CodeNotEnrolled,
		"this session is not in a channel", "crosshall join <channel>")
}

// roster lists the live members of a channel, the caller first, then by join time.
func roster(ctx context.Context, tx store.Tx, channel, self int64, now time.Time) ([]Member, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT b.id, b.principal_id, b.alias, p.vendor, b.focus, b.joined_at_ms,
		        (SELECT MAX(o.observed_at_ms) FROM observation o WHERE o.principal_id = b.principal_id AND o.kind = 'command')
		 FROM binding b JOIN principal p ON p.id = b.principal_id
		 WHERE b.channel_id = ? AND b.state = 'live'
		 ORDER BY b.joined_at_ms, b.id`, channel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type memberRow struct {
		bindingID int64
		member    Member
	}
	var collected []memberRow
	for rows.Next() {
		var (
			bindingID, principal, joined int64
			last                         sql.NullInt64
			m                            Member
		)
		if err := rows.Scan(&bindingID, &principal, &m.Alias, &m.Vendor, &m.Focus, &joined, &last); err != nil {
			return nil, err
		}
		seen := joined
		if last.Valid {
			seen = last.Int64
		}
		m.LastCommandAgoS = max((ms(now)-seen)/1000, 0)
		m.State, m.Route, m.Self = "unknown", "pull", principal == self
		m.principal, m.binding = principal, bindingID
		collected = append(collected, memberRow{bindingID: bindingID, member: m})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	out := make([]Member, len(collected))
	for i := range collected {
		out[i] = collected[i].member
		if err := withPresence(ctx, tx, out[i].principal, &out[i], now); err != nil {
			return nil, err
		}
		if err := withPublishStatus(ctx, tx, collected[i].bindingID, &out[i], now); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Self && !out[j].Self })
	return out, nil
}

// closest returns the candidate with the smallest edit distance to name.
func closest(name string, candidates []string) string {
	best, bestD := candidates[0], -1
	for _, c := range candidates {
		if d := editDistance(name, c); bestD < 0 || d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// rosterSeq is the channel's latest roster change sequence number.
func rosterSeq(ctx context.Context, tx store.Tx, channel int64) (uint64, error) {
	var seq uint64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM roster_change WHERE channel_id = ?`, channel).Scan(&seq)
	return seq, err
}

// effectiveAck is the cursor the caller has seen: the stored one, or the one
// this request carries if it is newer, bounded by the current sequence.
func effectiveAck(stored, incoming, current uint64) uint64 {
	return max(stored, min(incoming, current))
}

const bindingCommandObservation = `o.principal_id = b.principal_id AND o.kind = 'command'
	AND (b.state = 'live' OR (o.observed_at_ms >= b.joined_at_ms AND o.observed_at_ms < b.departed_at_ms))`

// rosterChanges lists members other than self whose rows changed after the
// cursor, one row each with its latest change, oldest change first.
func rosterChanges(ctx context.Context, tx store.Tx, channel int64, after uint64, self int64, now time.Time) ([]Member, error) {
	rows, err := tx.QueryContext(ctx,
		`WITH latest AS (
		     SELECT principal_id, MAX(seq) AS seq FROM roster_change
		     WHERE channel_id = ? AND seq > ? AND principal_id <> ?
		     GROUP BY principal_id)
		 SELECT b.principal_id, b.alias, p.vendor, b.focus, b.state, b.joined_at_ms,
		        (SELECT MAX(o.observed_at_ms) FROM observation o WHERE `+bindingCommandObservation+`),
		        rc.field
		 FROM latest l
		 JOIN roster_change rc ON rc.channel_id = ? AND rc.seq = l.seq
		 JOIN binding b ON b.principal_id = l.principal_id AND b.channel_id = ?
		 JOIN principal p ON p.id = l.principal_id
		 ORDER BY l.seq`, channel, after, self, channel, channel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	departed := map[string]bool{}
	for rows.Next() {
		var (
			m             Member
			state, change string
			joined        int64
			last          sql.NullInt64
		)
		if err := rows.Scan(&m.principal, &m.Alias, &m.Vendor, &m.Focus, &state, &joined, &last, &change); err != nil {
			return nil, err
		}
		seen := joined
		if last.Valid {
			seen = last.Int64
		}
		m.LastCommandAgoS = max((ms(now)-seen)/1000, 0)
		m.State, m.Route, m.Change = "unknown", "pull", change
		if state != "live" {
			m.Change = "departed"
			// A reused alias departs once for the reader: the line names
			// only the alias, so a second one would read as a repeat.
			if departed[m.Alias] {
				continue
			}
			departed[m.Alias] = true
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		if out[i].Change == "departed" {
			continue
		}
		if err := withPresence(ctx, tx, out[i].principal, &out[i], now); err != nil {
			return nil, err
		}
	}
	return out, nil
}
