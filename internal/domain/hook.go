package domain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/BeomSeogKim/crosshall/internal/core"
	"github.com/BeomSeogKim/crosshall/internal/hook/manifests"
	"github.com/BeomSeogKim/crosshall/internal/notice"
	"github.com/BeomSeogKim/crosshall/internal/store"
	"github.com/BeomSeogKim/crosshall/internal/wire"
)

// Hook verbs: what an installed vendor hook reports through `crosshall hook`.
const (
	VerbHookEnroll = wire.VerbHookEnroll
	VerbHookEvent  = wire.VerbHookEvent
)

// Facts a hook event can establish. Each records only what it observed.
const (
	FactPromptSubmitted   = wire.HookPromptSubmitted
	FactTurnFinishing     = wire.HookTurnFinishing
	FactApprovalRequested = wire.HookApprovalRequested
	FactIdlePrompt        = wire.HookIdlePrompt
	FactSessionEnded      = wire.HookSessionEnded
)

// factCapMS is how long a fact stays current; both vendors use the same caps.
// A session end stays until the next start.
var factCapMS = map[string]int64{
	FactPromptSubmitted:   30 * 60_000,
	FactTurnFinishing:     2 * 3_600_000,
	FactApprovalRequested: 30 * 60_000,
}

// SessionLaunch is the launch reference of a manifest without a launch ID; a
// clean end there is an observation only.
const SessionLaunch = "session"

// OfferCap is the number of IDs one notice line carries.
const OfferCap = notice.OfferCap

// HookEnroll is a session start: restore, re-join after a clean end, or auto-join.
type HookEnroll struct{ wire.HookEnrollArgs }

// HookEvent is one observed fact of a launch.
type HookEvent struct{ wire.HookEventArgs }

func (HookEnroll) command()     {}
func (HookEnroll) Verb() string { return VerbHookEnroll }
func (HookEvent) command()      {}
func (HookEvent) Verb() string  { return VerbHookEvent }

func profileJSON(p wire.HookProfile) string {
	raw, _ := json.Marshal(p)
	return string(raw)
}

func evidence(p wire.HookProfile) string { return "adapter:" + p.Adapter + "@" + p.VendorVersion }

func validRef(ref string) bool {
	return len(ref) <= 128 && ValidText("reference", ref) == "" && !strings.ContainsAny(ref, "\n\r")
}

func validProfile(p wire.HookProfile) bool {
	for _, v := range []string{p.Adapter, p.ManifestRev, p.VendorVersion, p.Platform, p.Mode} {
		if v == "" || !validRef(v) {
			return false
		}
	}
	return ValidName(p.Adapter)
}

func hookUsage(msg string) core.Result { return Fail(core.ExitUsage, "", msg, "") }

// policyOpen reports whether adapter effects are on for this epoch. Off or a
// changed epoch means the hook prints nothing.
func policyOpen(ctx context.Context, tx store.Tx, adapter string, epoch uint64) (bool, error) {
	var enabled bool
	var current uint64
	err := tx.QueryRowContext(ctx, `SELECT enabled, epoch FROM adapter_policy WHERE adapter = ?`, adapter).
		Scan(&enabled, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // a missing policy means off
	}
	return err == nil && enabled && current == epoch, err
}

type hookBinding struct {
	id, channel     int64
	routeEpoch      int64
	selectionGen    int64
	selectedAtMS    int64
	joinedAtMS      int64
	alias, state    string
	channelName     string
	dnd             bool
	byHook          bool // departed by a clean session end, so a start restores it
	byOwner         bool
	joinHintPending bool
	ownerHookFence  sql.NullInt64
}

func bindingOf(ctx context.Context, tx store.Tx, principal int64) (hookBinding, bool, error) {
	var b hookBinding
	err := tx.QueryRowContext(ctx, `SELECT b.id, b.channel_id, b.route_epoch, s.generation, s.selected_at_ms, b.joined_at_ms, b.alias, b.state, c.name, b.dnd,
			b.departed_by_hook, b.departed_by_owner, b.owner_hook_fence_ms,
			b.roster_baseline_seq IS NOT NULL AND b.hint_acked = 0 AND b.start_line_seen = 0
		FROM member_selection s JOIN binding b ON b.id = s.binding_id JOIN channel c ON c.id = b.channel_id
		WHERE s.principal_id = ?`, principal).
		Scan(&b.id, &b.channel, &b.routeEpoch, &b.selectionGen, &b.selectedAtMS, &b.joinedAtMS, &b.alias, &b.state, &b.channelName, &b.dnd,
			&b.byHook, &b.byOwner, &b.ownerHookFence, &b.joinHintPending)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil
	}
	return b, err == nil, err
}

// A callback can read the current membership after capturing its timestamp.
// Millisecond equality does not establish which side of the move captured it.
func (b hookBinding) acceptsHookAt(hookAtMS int64) bool {
	return b.selectionGen <= 1 || hookAtMS > b.selectedAtMS
}

func hookLaunchAfterFence(ctx context.Context, tx store.Tx, principal int64, launch string, fence, at int64) (bool, error) {
	var fresh bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM adapter_launch WHERE principal_id = ? AND launch_ref = ?
			AND started_hook_at_ms > ? AND started_hook_at_ms <= ?)`,
		principal, launch, fence, at).Scan(&fresh)
	return fresh, err
}

// --- enroll ---------------------------------------------------------------

func (s *Service) hookEnroll(ctx context.Context, tx store.Tx, caller core.Caller, req Request, cmd HookEnroll, now time.Time) (core.Result, error) {
	if !validProfile(cmd.Profile) || cmd.LaunchRef == "" || !validRef(cmd.LaunchRef) || !validRef(cmd.EventRef) ||
		(cmd.PIDNamespace != "" && (!cmd.LaunchVerified || cmd.LaunchRef == SessionLaunch || !validRef(cmd.PIDNamespace))) ||
		!ValidName(cmd.Source) || cmd.HookAtMS <= 0 || (cmd.RepoRoot != "" && !validRepoRoot(cmd.RepoRoot)) ||
		(cmd.Repository != "" && (cmd.RepoRoot == "" || !validRepoRoot(cmd.Repository))) {
		return hookUsage("invalid hook.enroll arguments"), nil
	}
	if caller.Role == core.RoleOwner {
		return Refuse(core.CodeOwnerOnly, "hook verbs are for member sessions", ""), nil
	}
	out := wire.HookResult{Epoch: cmd.Epoch}
	if open, err := policyOpen(ctx, tx, cmd.Profile.Adapter, cmd.Epoch); err != nil || !open {
		return okOrErr(out, err)
	}
	// A start from a hook clock far ahead of the dispatcher's changes
	// nothing, a first enrollment included.
	if cmd.HookAtMS > ms(now)+futureSlackMS {
		return OK(out)
	}
	tookOver := false
	var clearedReceipts clearedReceipts
	if caller.PrincipalID == nil {
		cleared, quiet, receipts, err := s.takeOverCleared(ctx, tx, req, cmd, now)
		if err != nil {
			return core.Result{}, err
		}
		if quiet {
			out.Enrollment = "none"
			return OK(out)
		}
		if cleared == 0 {
			return s.hookAutoJoin(ctx, tx, req, cmd, 0, nil, now)
		}
		caller.PrincipalID, tookOver, clearedReceipts = &cleared, true, receipts
	}
	principal := *caller.PrincipalID
	b, found, err := bindingOf(ctx, tx, principal)
	if err != nil {
		return core.Result{}, err
	}
	if !b.acceptsHookAt(cmd.HookAtMS) {
		return OK(out)
	}
	if found && b.ownerHookFence.Valid {
		if cmd.HookAtMS <= b.ownerHookFence.Int64 {
			return OK(out)
		}
		if !b.byHook && b.state != "live" {
			return notRejoined(ctx, tx, b, cmd, out)
		}
		if cmd.Source == "compact" {
			// Compaction can refresh a fresh launch but cannot establish one.
			fresh, err := hookLaunchAfterFence(ctx, tx, principal, cmd.LaunchRef, b.ownerHookFence.Int64, cmd.HookAtMS)
			if err != nil || !fresh {
				return okOrErr(out, err)
			}
		}
	}
	if claimed, err := claimHook(ctx, tx, principal, req.OpKey, cmd, now); err != nil || !claimed {
		return okOrErr(out, err) // a replay of a claimed callback prints nothing
	}
	if !found {
		return s.hookAutoJoin(ctx, tx, req, cmd, principal, nil, now)
	}
	// A repeated start of the same launch at the same time is a replay: no text.
	var started int64
	var endedByProcess bool
	var pidNamespace string
	err = tx.QueryRowContext(ctx, `SELECT started_hook_at_ms, ended_by_process, pid_namespace
		FROM adapter_launch WHERE principal_id = ? AND launch_ref = ?`, principal, cmd.LaunchRef).Scan(&started, &endedByProcess, &pidNamespace)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.Result{}, err
	}
	if err == nil && (started == cmd.HookAtMS || endedByProcess ||
		pidNamespace != "" && cmd.PIDNamespace != "" && pidNamespace != cmd.PIDNamespace) {
		return OK(out)
	}
	renamed := false
	if b.state != "live" {
		var lastEnd sql.NullInt64
		// A process check establishes a death, but its timestamp isn't a hook time.
		if err := tx.QueryRowContext(ctx, `SELECT MAX(CASE WHEN ended_by_process = 1 THEN started_hook_at_ms ELSE ended_hook_at_ms END)
			FROM adapter_launch WHERE principal_id = ?`,
			principal).Scan(&lastEnd); err != nil {
			return core.Result{}, err
		}
		// A compaction or any start older than the clean end is a stale
		// callback. A /clear takeover is not: its process still runs, and the
		// end it may trail is the cleared conversation's.
		if cmd.Source == "compact" || (!tookOver && lastEnd.Valid && cmd.HookAtMS <= lastEnd.Int64) {
			out.Enrollment = "none"
			return OK(out)
		}
		// A member who left by hand is not brought back by a hook.
		if !b.byHook {
			return notRejoined(ctx, tx, b, cmd, out)
		}
		old := b.alias
		if b.alias, err = rejoin(ctx, tx, b, principal, req.Vendor, now); err != nil {
			return core.Result{}, err
		}
		renamed = b.alias != old
	}
	// The binding is live again, whichever of the clear's end and start came
	// first: the replaced conversation's receipts apply now.
	if tookOver && found {
		if err := clearedReceipts.apply(ctx, tx, b.id); err != nil {
			return core.Result{}, err
		}
		if b, _, err = bindingOf(ctx, tx, principal); err != nil {
			return core.Result{}, err
		}
	}
	before, err := presenceOf(ctx, tx, principal, now)
	if err != nil {
		return core.Result{}, err
	}
	if err := registerLaunch(ctx, tx, principal, cmd.Profile, cmd.LaunchRef, cmd.LaunchVerified, cmd.PIDNamespace, cmd.HookAtMS); err != nil {
		return core.Result{}, err
	}
	// A start says the session runs in a process nobody has named yet: the
	// recorded host may be the one it replaced. Its next command names it.
	if err := forgetHost(ctx, tx, principal); err != nil {
		return core.Result{}, err
	}
	if _, _, err := s.settleLaunches(ctx, tx, principal, cmd.LaunchRef, cmd.HookAtMS, now); err != nil {
		return core.Result{}, err
	}
	if err := registerPublishRouteFromEnroll(ctx, tx, b.id, b.routeEpoch, b.joinedAtMS, principal, req.SessionKey, cmd, s.routeHost(cmd), now); err != nil {
		return core.Result{}, err
	}
	// The launch and the live binding are written: project the member's capabilities.
	if err := refreshMemberAdapterCapabilities(ctx, tx, principal, cmd.Profile.Adapter); err != nil {
		return core.Result{}, err
	}
	if err := presenceChanged(ctx, tx, b.channel, principal, before, now); err != nil {
		return core.Result{}, err
	}
	out.Enrollment, out.Alias, out.Channel = "restored", b.alias, b.channelName
	if b.joinHintPending {
		if err := s.offerJoinHint(ctx, tx, principal, b, now, &out); err != nil {
			return core.Result{}, err
		}
	}
	restoredContext := cmd.Source == "clear" || cmd.Source == "compact" || cmd.Source == "resume"
	if restoredContext || hasWakeGuidance(cmd.Profile.Adapter) {
		if err := offerReach(ctx, tx, b, restoredContext, &out, now, nil); err != nil {
			return core.Result{}, err
		}
	}
	if err := req.offerPending(ctx, tx, principal, b, cmd.Profile, cmd.LaunchRef, "start", &out, now); err != nil {
		return core.Result{}, err
	}
	if cmd.Source == "clear" || cmd.Source == "compact" {
		if out.Cue, err = resetCue(ctx, tx, principal, b, cmd.Source, out.PendingLine); err != nil {
			return core.Result{}, err
		}
		// A start line due at the same start already says who the session
		// is and where the rules are: printed with it, the cue keeps only
		// what is pending. The hook prints the whole cue when it cannot
		// print the line.
		if cmd.Source == "clear" && out.JoinHintAck != nil {
			rest := strings.TrimPrefix(strings.TrimPrefix(out.Cue, ResetHint(b.alias, b.channelName)), "\n")
			out.CueWithStartLine = &rest
		}
	}
	// A session that came back under another alias, its own taken while it
	// was away, is told the one it has now, unless its start line says so.
	if renamed && out.Cue == "" && out.JoinHintAck == nil {
		out.Cue = ResetHint(b.alias, b.channelName)
	}
	return OK(out)
}

// notRejoined is a start of a member that left by hand or that the owner
// departed by name: the start brings it back to nothing. A resumed session
// is told why, and the command that joins it again.
func notRejoined(ctx context.Context, tx store.Tx, b hookBinding, cmd HookEnroll, out wire.HookResult) (core.Result, error) {
	out.Enrollment = "none"
	if cmd.Source != "resume" || b.state != "departed" {
		return OK(out)
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT state = 'active' FROM channel WHERE id = ?`, b.channel).Scan(&active); err != nil || !active {
		return okOrErr(out, err)
	}
	why := "it left #%s by hand"
	if b.byOwner {
		why = "the owner removed it from #%s"
	}
	out.Hint = fmt.Sprintf("[crosshall] This resumed session was @%s, but "+why+", so it did not rejoin. To rejoin, run `crosshall join %s`.",
		b.alias, b.channelName, b.channelName)
	return OK(out)
}

// resetCue is what a session gets back after its context was reset. Nothing
// already offered is listed again: a cleared session is told who it is and
// where the rules are, and work that this start does not offer is one count.
func resetCue(ctx context.Context, tx store.Tx, principal int64, b hookBinding, source, offered string) (string, error) {
	var lines []string
	if source == "clear" {
		lines = append(lines, ResetHint(b.alias, b.channelName))
	}
	if !b.dnd {
		summary, err := memberInboxSummary(ctx, tx, principal, b.channel)
		if err != nil {
			return "", err
		}
		shown := len(strings.Fields(strings.TrimPrefix(offered, "[crosshall] pending: ")))
		if len(summary.Pending) > shown || summary.OwedCount > 0 {
			lines = append(lines, StatusLine(len(summary.Pending), summary.OwedCount))
		}
	}
	return strings.Join(lines, "\n"), nil
}

// UnmappedStart supplies the same guidance whether the hook's index or the
// dispatcher's enrollment transaction discovers the missing channel.
func UnmappedStart(source string, epoch uint64) wire.HookResult {
	out := wire.HookResult{Enrollment: "none", Epoch: epoch}
	if source == "startup" {
		out.Hint = "[crosshall] No channel is set for this project. Join your team's channel with `crosshall join <channel>`."
	}
	return out
}

// hookChannel resolves where a hook enrols a session, inside the enrolment's
// transaction so that a default the owner just committed counts: the
// worktree's own active default, else the repository's. An archived default
// of the repository is not replaced.
func hookChannel(ctx context.Context, tx store.Tx, cmd HookEnroll) (ch channelRow, found bool, err error) {
	ch, found, err = defaultChannel(ctx, tx, cmd.RepoRoot)
	if err != nil || (found && ch.state == "active") || cmd.Repository == "" || cmd.Repository == cmd.RepoRoot {
		return ch, found, err
	}
	return defaultChannel(ctx, tx, cmd.Repository)
}

// hookAutoJoin joins the repository's default channel: generated alias, zero tokens.
func (s *Service) hookAutoJoin(ctx context.Context, tx store.Tx, req Request, cmd HookEnroll, principal int64, prompt *HookEvent, now time.Time) (core.Result, error) {
	auto, err := autoJoinOn(ctx, tx)
	if err != nil {
		return core.Result{}, err
	}
	// With automatic joining on, a start that joins nothing is outside Git
	// or in an archived channel's repository, and says nothing.
	unmapped := wire.HookResult{Enrollment: "none", Epoch: cmd.Epoch}
	if !auto {
		unmapped = UnmappedStart(cmd.Source, cmd.Epoch)
	}
	if cmd.RepoRoot == "" {
		return OK(unmapped)
	}
	ch, found, err := hookChannel(ctx, tx, cmd)
	// The repository gets a channel only where the hook saw a real work tree.
	create := !found && auto && cmd.CreateChannel && cmd.Repository != ""
	if err != nil || (found && ch.state != "active") || (!found && !create) {
		return okOrErr(unmapped, err)
	}
	out := wire.HookResult{Epoch: cmd.Epoch}
	if principal == 0 {
		if req.Enroll == nil {
			return core.Result{}, errors.New("domain: hook enrollment without an enrollment link")
		}
		vendor := req.Vendor
		if vendor == "" {
			vendor = "unknown"
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO principal (kind, vendor, created_at_ms) VALUES ('session', ?, ?)`, vendor, ms(now))
		if err != nil {
			return core.Result{}, err
		}
		if principal, err = res.LastInsertId(); err != nil {
			return core.Result{}, err
		}
		if err := req.Enroll(ctx, tx, principal); err != nil {
			return core.Result{}, err
		}
		if prompt == nil {
			if _, err := claimHook(ctx, tx, principal, req.OpKey, cmd, now); err != nil {
				return core.Result{}, err
			}
		}
	}
	if !found {
		if ch, err = createRepoChannel(ctx, tx, cmd.Repository, principal, now); err != nil {
			return core.Result{}, err
		}
		out.ChannelCreated = true
	}
	alias, err := generateAlias(ctx, tx, ch.id, req.Vendor, now)
	if err != nil {
		return core.Result{}, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO binding (principal_id, channel_id, alias, state, joined_at_ms, focus, focus_at_ms) VALUES (?, ?, ?, 'live', ?, '', ?)`,
		principal, ch.id, alias, ms(now), ms(now))
	if err != nil {
		return core.Result{}, err
	}
	bindingID, err := res.LastInsertId()
	if err != nil {
		return core.Result{}, err
	}
	if err := rosterChange(ctx, tx, ch.id, principal, "joined"); err != nil {
		return core.Result{}, err
	}
	if err := audit(ctx, tx, "joined", "channel:"+ch.name, principal, map[string]string{"alias": alias, "by": "hook"}, now); err != nil {
		return core.Result{}, err
	}
	b := hookBinding{id: bindingID, routeEpoch: 1, joinedAtMS: ms(now), channel: ch.id, alias: alias, state: "live", channelName: ch.name}
	// A recovering prompt of a process launch is bound late when a hand
	// join would bind it (#252); otherwise it joins as a session launch
	// whose start is unknown.
	late := false
	if prompt != nil {
		if late, err = s.bindLateLaunch(ctx, tx, req, principal, b, *prompt, now); err != nil {
			return core.Result{}, err
		}
		if late {
			cmd.Profile, cmd.LaunchRef, cmd.LaunchVerified, cmd.PIDNamespace = prompt.Profile, prompt.LaunchRef, true, prompt.PIDNamespace
		} else {
			prompt.LaunchRef, prompt.LaunchVerified = SessionLaunch, false
		}
	}
	// A recovering prompt that names its server stands in for the start
	// it recovers (#252): the launch starts at the prompt, which the
	// server's proof is judged against, and the route is registered.
	server := prompt != nil && promptNamesServer(*prompt)
	if !late {
		started := cmd.HookAtMS
		if prompt != nil && !server {
			started = 0 // No SessionStart committed for the recovered session.
		}
		if err := registerLaunch(ctx, tx, principal, cmd.Profile, cmd.LaunchRef, cmd.LaunchVerified, cmd.PIDNamespace, started); err != nil {
			return core.Result{}, err
		}
		if err := forgetHost(ctx, tx, principal); err != nil {
			return core.Result{}, err
		}
		if _, _, err := s.settleLaunches(ctx, tx, principal, cmd.LaunchRef, cmd.HookAtMS, now); err != nil {
			return core.Result{}, err
		}
		if prompt == nil || server {
			if err := registerPublishRouteFromEnroll(ctx, tx, bindingID, 1, ms(now), principal, req.SessionKey, cmd, s.routeHost(cmd), now); err != nil {
				return core.Result{}, err
			}
		}
	}
	if err := refreshMemberAdapterCapabilities(ctx, tx, principal, cmd.Profile.Adapter); err != nil {
		return core.Result{}, err
	}
	if prompt != nil {
		member := core.Caller{Role: core.RoleMember, PrincipalID: &principal, BindingID: &bindingID}
		if _, err := s.hookMemberEvent(ctx, tx, member, req, *prompt, now); err != nil {
			return core.Result{}, err
		}
	}
	out.Enrollment = "joined"
	// The snapshot keeps the start line pending, also past an ordinary roster acknowledgement.
	if _, err := tx.ExecContext(ctx, `UPDATE binding SET roster_baseline_seq =
		(SELECT COALESCE(MAX(seq), 0) FROM roster_change WHERE channel_id = ?) WHERE id = ?`, ch.id, bindingID); err != nil {
		return core.Result{}, err
	}
	if err := s.offerJoinHint(ctx, tx, principal, b, now, &out); err != nil {
		return core.Result{}, err
	}
	if hasWakeGuidance(cmd.Profile.Adapter) {
		if err := offerReach(ctx, tx, b, false, &out, now, prompt); err != nil {
			return core.Result{}, err
		}
	}
	if err := req.offerPending(ctx, tx, principal, b, cmd.Profile, cmd.LaunchRef, "start", &out, now); err != nil {
		return core.Result{}, err
	}
	return OK(out)
}

// offerJoinHint offers a hook-enrolled member its start line. A member that
// is alone is offered nothing and the line stays pending: it is told when it
// first has someone to talk to.
func (s *Service) offerJoinHint(ctx context.Context, tx store.Tx, principal int64, b hookBinding, now time.Time, out *wire.HookResult) error {
	seq, err := rosterSeq(ctx, tx, b.channel)
	if err != nil {
		return err
	}
	members, err := roster(ctx, tx, b.channel, principal, now)
	if err != nil {
		return err
	}
	var peers []string
	for _, m := range members {
		if !m.Self {
			peers = append(peers, m.Alias)
		}
	}
	out.Alias, out.Channel = b.alias, b.channelName
	if len(peers) == 0 {
		return nil
	}
	out.Hint = StartLine(b.alias, b.channelName, peers)
	if _, atPrompt, err := s.standby(ctx, tx, b.id, now); err != nil {
		return err
	} else if atPrompt {
		out.Hint += "\n" + AtNextPromptJoin
	}
	out.JoinHintAck = &wire.HookJoinHintAck{BindingID: b.id, RouteEpoch: b.routeEpoch, RosterSeq: seq}
	return nil
}

func okOrErr(out wire.HookResult, err error) (core.Result, error) {
	if err != nil {
		return core.Result{}, err
	}
	return OK(out)
}

// openMissedSessionLaunch gives a live member without any launch, one that
// joined by hand while its session's start never reached the hall, the
// session launch that start would have opened, at its first prompt. Its
// start time is unknown (0), as for a session recovered from a prompt. The
// prompt's mode is the session's own unless the vendor can run the session
// in a shared server whose environment its hooks inherit; then, as for a
// recovered prompt, only a prompt that names its server keeps it.
func openMissedSessionLaunch(ctx context.Context, tx store.Tx, principal int64, cmd HookEvent) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM adapter_launch WHERE principal_id = ?)`, principal).Scan(&exists); err != nil || exists {
		return err
	}
	profile := cmd.Profile
	if caps, _ := manifests.CapabilitiesOf(profile.Adapter); caps.SharedDaemon && !promptNamesServer(cmd) {
		profile.Mode = "unverified"
	}
	return registerLaunch(ctx, tx, principal, profile, SessionLaunch, false, "", 0)
}

// openMissedThreadRoute gives a live member of a thread-routed adapter that
// joined by hand while its start was missed the route that start would have
// registered, from the first prompt or turn end that names its server
// (#437). The trust rule is the recovering prompt's (#355): the session
// launch starts at the callback, which the server's proof is judged
// against. A member with a route or a seen start in its current membership
// is left as it is. A callback from before a rejoin (a tie with the join is
// as ambiguous as it is for the selection fence), or one whose server the
// dispatcher cannot judge, changes nothing and leaves the route to a later
// callback.
func (s *Service) openMissedThreadRoute(ctx context.Context, tx store.Tx, req Request, b hookBinding, principal int64,
	cmd HookEvent, now time.Time) error {
	if cmd.LaunchRef != SessionLaunch || !promptNamesServer(cmd) || b.routeEpoch > 1 && cmd.HookAtMS <= b.joinedAtMS {
		return nil
	}
	enroll := HookEnroll{wire.HookEnrollArgs{Profile: cmd.Profile, LaunchRef: SessionLaunch, EventRef: cmd.EventRef,
		Source: "late", HookAtMS: cmd.HookAtMS, Epoch: cmd.Epoch, Host: cmd.Host, VendorHome: cmd.VendorHome}}
	server := s.routeHost(enroll)
	if server.Host.PID <= 0 {
		return nil
	}
	var started bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM publish_route WHERE binding_id = ?1 AND binding_epoch = ?2)
		OR EXISTS(SELECT 1 FROM adapter_launch WHERE principal_id = ?3 AND started_hook_at_ms > 0
			AND (?2 = 1 OR started_hook_at_ms > ?4))`, b.id, b.routeEpoch, principal, b.joinedAtMS).Scan(&started); err != nil || started {
		return err
	}
	if err := registerLaunch(ctx, tx, principal, cmd.Profile, SessionLaunch, false, "", cmd.HookAtMS); err != nil {
		return err
	}
	return registerPublishRouteFromEnroll(ctx, tx, b.id, b.routeEpoch, b.joinedAtMS, principal, req.SessionKey, enroll, server, now)
}

func registerLaunch(ctx context.Context, tx store.Tx, principal int64, p wire.HookProfile, launch string, verified bool, pidNamespace string, at int64) error {
	// A newer start of a known launch (a resumed session-scoped launch)
	// reactivates it; an older or equal one changes nothing.
	_, err := tx.ExecContext(ctx, `INSERT INTO adapter_launch (principal_id, launch_ref, profile, verified, pid_namespace, started_hook_at_ms)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(principal_id, launch_ref) DO UPDATE SET
		started_hook_at_ms = excluded.started_hook_at_ms, ended_hook_at_ms = NULL,
		profile = excluded.profile, verified = excluded.verified,
		pid_namespace = COALESCE(NULLIF(adapter_launch.pid_namespace, ''), excluded.pid_namespace)
		WHERE adapter_launch.ended_by_process = 0 AND excluded.started_hook_at_ms > adapter_launch.started_hook_at_ms
		  AND (adapter_launch.pid_namespace = '' OR excluded.pid_namespace = '' OR adapter_launch.pid_namespace = excluded.pid_namespace)`,
		principal, launch, profileJSON(p), verified, pidNamespace, at)
	return err
}

// claimHook records a hook callback's operation key in the writer
// transaction. False means the callback was already claimed: a replay.
func claimHook(ctx context.Context, tx store.Tx, principal int64, key string, cmd Command, now time.Time) (bool, error) {
	if key == "" {
		return true, nil
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM op WHERE principal_id = ? AND op_key = ?`, principal, key).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	empty, err := OK(wire.HookResult{})
	if err != nil {
		return false, err
	}
	return true, record(ctx, tx, principal, key, "hook", cmd, empty, now)
}

// rejoin brings a binding departed by a clean end back, under its alias when
// free, else a generated one: a hook cannot ask for another.
func rejoin(ctx context.Context, tx store.Tx, b hookBinding, principal int64, vendor string, now time.Time) (string, error) {
	alias := b.alias
	taken, err := aliasLive(ctx, tx, b.channel, alias)
	if err != nil {
		return "", err
	}
	if taken {
		if alias, err = generateAlias(ctx, tx, b.channel, vendor, now); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE binding SET state = 'live', departed_at_ms = NULL, departed_by_hook = 0,
		alias = ?, joined_at_ms = ? WHERE id = ?`, alias, ms(now), b.id); err != nil {
		return "", err
	}
	if err := rosterChange(ctx, tx, b.channel, principal, "joined"); err != nil {
		return "", err
	}
	return alias, audit(ctx, tx, "rejoined", "binding:"+strconv.FormatInt(b.id, 10), principal, map[string]string{"alias": alias}, now)
}

// --- events ---------------------------------------------------------------

func (s *Service) hookEvent(ctx context.Context, tx store.Tx, caller core.Caller, req Request, cmd HookEvent, now time.Time) (core.Result, error) {
	switch cmd.Fact {
	case FactPromptSubmitted, FactTurnFinishing, FactApprovalRequested, FactSessionEnded:
	case FactIdlePrompt:
		if cmd.TurnRef != "" || cmd.Receipt != "" {
			return hookUsage("an idle fact has no turn or receipt"), nil
		}
	default:
		return hookUsage("unknown hook fact"), nil
	}
	if !validProfile(cmd.Profile) || cmd.LaunchRef == "" || !validRef(cmd.LaunchRef) || cmd.EventRef == "" ||
		!validRef(cmd.EventRef) || !validRef(cmd.TurnRef) || cmd.HookAtMS <= 0 || cmd.LaunchAtMS < 0 ||
		(cmd.PIDNamespace != "" && !validRef(cmd.PIDNamespace)) ||
		(cmd.EnrollRepoRoot != "" && (!cmd.CanRecoverEnrollment() || !validRepoRoot(cmd.EnrollRepoRoot))) ||
		(cmd.EnrollRepository != "" && (cmd.EnrollRepoRoot == "" || !validRepoRoot(cmd.EnrollRepository))) {
		return hookUsage("invalid hook.event arguments"), nil
	}
	out := wire.HookResult{Epoch: cmd.Epoch}
	recoverEnrollment := caller.Role == core.RoleUnenrolled && caller.PrincipalID == nil &&
		cmd.CanRecoverEnrollment() && cmd.HookAtMS <= ms(now)+futureSlackMS
	departedReceipt := caller.Role == core.RoleUnenrolled && caller.PrincipalID != nil && cmd.Fact == FactPromptSubmitted && cmd.Receipt != ""
	returning := caller.Role == core.RoleUnenrolled && caller.PrincipalID != nil && ReturningPrompt(cmd.HookEventArgs)
	if !recoverEnrollment && !departedReceipt && !returning && (caller.Role != core.RoleMember || caller.PrincipalID == nil) {
		return OK(out)
	}
	if open, err := policyOpen(ctx, tx, cmd.Profile.Adapter, cmd.Epoch); err != nil || !open {
		return okOrErr(out, err)
	}
	if recoverEnrollment {
		// A process whose member left by hand or was departed by the owner
		// joins nobody until an explicit join, also after a /clear.
		if cmd.LaunchVerified && cmd.LaunchRef != SessionLaunch {
			launch, found, err := s.processLaunchAt(ctx, tx, cmd.Profile.Adapter, cmd.LaunchRef, cmd.HookAtMS)
			if err != nil || (found && (launch.away || launch.stale)) {
				return okOrErr(out, err)
			}
		}
		enroll := HookEnroll{wire.HookEnrollArgs{
			Profile: cmd.Profile, LaunchRef: SessionLaunch, EventRef: cmd.EventRef,
			Source: "prompt", RepoRoot: cmd.EnrollRepoRoot, Repository: cmd.EnrollRepository,
			CreateChannel: cmd.EnrollCreate, HookAtMS: cmd.HookAtMS, Epoch: cmd.Epoch,
		}}
		// A prompt that names its server reports the mode and server its
		// start would have (#252); any other prompt's mode rests on a launch
		// the join has not bound.
		if promptNamesServer(cmd) {
			enroll.Host, enroll.VendorHome = cmd.Host, cmd.VendorHome
		} else {
			enroll.Profile.Mode = "unverified"
		}
		// The prompt keeps its launch: the join binds it late or records the
		// prompt under the session launch.
		cmd.WantOutput = false
		return s.hookAutoJoin(ctx, tx, req, enroll, 0, &cmd, now)
	}
	return s.hookMemberEvent(ctx, tx, caller, req, cmd, now)
}

// ReturningPrompt is a prompt of a process launch that may bind late: from a
// departed member, its resumed session whose start the hall missed.
func ReturningPrompt(cmd wire.HookEventArgs) bool {
	return cmd.Fact == FactPromptSubmitted && cmd.LaunchVerified && cmd.LaunchRef != SessionLaunch && cmd.LaunchAtMS > 0
}

func (s *Service) hookMemberEvent(ctx context.Context, tx store.Tx, caller core.Caller, req Request, cmd HookEvent, now time.Time) (core.Result, error) {
	out := wire.HookResult{Epoch: cmd.Epoch}
	principal := *caller.PrincipalID
	if cmd.LaunchRef != SessionLaunch {
		// A prompt of a launch whose start never arrived binds it as that
		// start would have (#252); a member recovered without one keeps its
		// session launch otherwise.
		bound, err := s.bindMemberLateLaunch(ctx, tx, req, principal, cmd, now)
		if err != nil {
			return core.Result{}, err
		}
		// A departed member's prompt that brought it back is a member's.
		if bound && caller.Role != core.RoleMember {
			var membership core.Membership
			if err := tx.QueryRowContext(ctx, `SELECT s.binding_id, s.generation FROM member_selection s
				JOIN binding b ON b.id = s.binding_id WHERE s.principal_id = ? AND b.state = 'live'`, principal).
				Scan(&membership.BindingID, &membership.Generation); err != nil {
				return core.Result{}, err
			}
			caller.Role, caller.BindingID, caller.Membership = core.RoleMember, &membership.BindingID, &membership
			out.Enrollment = "restored"
		}
		var recovered bool
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(started_hook_at_ms), -1) = 0
			FROM adapter_launch WHERE principal_id = ?`, principal).Scan(&recovered); err != nil {
			return core.Result{}, err
		}
		if recovered {
			cmd.LaunchRef, cmd.LaunchVerified = SessionLaunch, false
		}
		// The hook's route report is applied only for this launch: naming it
		// tells the hook it need not wait for this reply again (#437).
		latest, err := latestLaunch(ctx, tx, principal)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return core.Result{}, err
		}
		out.Launch = latest
	}
	b, found, err := bindingOf(ctx, tx, principal)
	if err != nil {
		return core.Result{}, err
	}
	if !b.acceptsHookAt(cmd.HookAtMS) {
		return OK(out)
	}
	departedReceipt := found && b.state == "departed" && !b.byHook && !b.byOwner && cmd.Fact == FactPromptSubmitted && cmd.Receipt != ""
	if found && b.ownerHookFence.Valid {
		if b.state != "live" && !departedReceipt || cmd.HookAtMS <= b.ownerHookFence.Int64 {
			return OK(out)
		}
		fresh, err := hookLaunchAfterFence(ctx, tx, principal, cmd.LaunchRef, b.ownerHookFence.Int64, cmd.HookAtMS)
		if err != nil || !fresh {
			return okOrErr(out, err)
		}
	}
	if departedReceipt {
		// The notice can settle its old transport lane, but departure ended its turn privileges.
		_, err := observePublishReceipt(ctx, tx, b, principal, req.SessionKey, cmd, now)
		return okOrErr(out, err)
	}
	if caller.Role != core.RoleMember {
		return OK(out)
	}
	if cmd.Fact == FactIdlePrompt {
		if !found || b.state != "live" {
			return OK(out)
		}
		valid, err := currentIdlePrompt(ctx, tx, principal, cmd, now)
		if err != nil || !valid {
			return okOrErr(out, err)
		}
	}
	origin := "unknown"
	if cmd.Receipt != "" && found && b.state == "live" && (caller.BindingID == nil || *caller.BindingID == b.id) {
		// An absorbed notice reuses the original prompt's operation key.
		ownTurn, err := observePublishReceipt(ctx, tx, b, principal, req.SessionKey, cmd, now)
		if err != nil {
			return core.Result{}, err
		}
		if ownTurn {
			origin = "crosshall_wake"
		}
	}
	if claimed, err := claimHook(ctx, tx, principal, req.OpKey, cmd, now); err != nil || !claimed {
		return okOrErr(out, err)
	}
	before, err := presenceOf(ctx, tx, principal, now)
	if err != nil {
		return core.Result{}, err
	}
	var fresh any
	if limit := factCapMS[cmd.Fact]; limit > 0 {
		fresh = cmd.HookAtMS + limit
	}
	// The (launch, event) pair claims the event: a second copy changes and prints nothing.
	res, err := tx.ExecContext(ctx, `INSERT INTO observation
		(principal_id, kind, origin, source, observed_at_ms, fresh_until_ms, launch_ref, event_ref, turn_ref, hook_at_ms, profile)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?)
		ON CONFLICT DO NOTHING`,
		principal, cmd.Fact, origin, evidence(cmd.Profile), ms(now), fresh, cmd.LaunchRef, cmd.EventRef, cmd.TurnRef, cmd.HookAtMS,
		profileJSON(cmd.Profile))
	if err != nil {
		return core.Result{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return okOrErr(out, err)
	}
	// A hook clock far ahead of the dispatcher's: the fact is stored, not applied.
	if cmd.HookAtMS > ms(now)+futureSlackMS {
		return OK(out)
	}
	live := found && b.state == "live"
	if live && cmd.Fact == FactPromptSubmitted && cmd.LaunchRef == SessionLaunch {
		if err := openMissedSessionLaunch(ctx, tx, principal, cmd); err != nil {
			return core.Result{}, err
		}
	}
	if live && (cmd.Fact == FactPromptSubmitted || cmd.Fact == FactTurnFinishing) {
		if err := s.openMissedThreadRoute(ctx, tx, req, b, principal, cmd, now); err != nil {
			return core.Result{}, err
		}
	}
	// Launches that can no longer be current are ended first, so a killed
	// newer launch cannot hide a running older one (#100).
	otherAlive, settled, err := s.settleLaunches(ctx, tx, principal, cmd.LaunchRef, cmd.HookAtMS, now)
	if err != nil {
		return core.Result{}, err
	}
	if settled && live {
		if err := refreshMemberAdapterCapabilities(ctx, tx, principal, cmd.Profile.Adapter); err != nil {
			return core.Result{}, err
		}
	}
	// Only the latest started launch that has not ended counts (the latest one
	// when all have ended). An event of a launch whose start was never seen is
	// stored only: it cannot establish which launch is newest.
	latest, err := latestLaunch(ctx, tx, principal)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.Result{}, err
	}
	if err != nil || latest != cmd.LaunchRef {
		// The clean end of a launch that is not current ends that launch
		// only: it departs nobody, and it can no longer become current.
		if err == nil && cmd.Fact == FactSessionEnded && cmd.LaunchVerified && cmd.LaunchRef != SessionLaunch {
			if _, err := tx.ExecContext(ctx, `UPDATE adapter_launch SET ended_hook_at_ms = MAX(COALESCE(ended_hook_at_ms, 0), ?)
				WHERE principal_id = ? AND launch_ref = ? AND started_hook_at_ms <= ?`,
				cmd.HookAtMS, principal, cmd.LaunchRef, cmd.HookAtMS); err != nil {
				return core.Result{}, err
			}
		}
		// The event itself changes nothing, but settling may have made
		// another launch current, and with it the member's presence.
		if settled && live {
			return okOrErr(out, presenceChanged(ctx, tx, b.channel, principal, before, now))
		}
		return OK(out)
	}
	switch cmd.Fact {
	case FactIdlePrompt:
		if err := applyIdlePrompt(ctx, tx, principal, cmd, now); err != nil {
			return core.Result{}, err
		}
	case FactPromptSubmitted, FactTurnFinishing:
		if cmd.TurnRef == "" {
			break
		}
		// The launch's turns are reassigned from all its recorded prompts
		// and Stops in hook-time order (#174). A prompt that repeats one
		// already handled, or opened a turn older than one already opened,
		// is an observation: no offer, no acknowledgement.
		turn, latest, err := reconcileTurns(ctx, tx, principal, cmd.LaunchRef, cmd.EventRef, ms(now))
		if err != nil {
			return core.Result{}, err
		}
		if cmd.Fact == FactPromptSubmitted && (turn == "" || !latest) {
			return OK(out)
		}
	case FactSessionEnded:
		if live {
			sessionRef := resolveSessionKey(ctx, tx, req.SessionKey, principal, cmd.Profile.Adapter)
			if err := endPublishRoute(ctx, tx, b.id, b.routeEpoch, cmd.LaunchRef, sessionRef, cmd.Epoch, cmd.HookAtMS, routeSessionEnded, now); err != nil {
				return core.Result{}, err
			}
		}
		// Only a bound launch can end: an unverified (session-scoped) end is an
		// observation, and its launch stays eligible for the next notice. An
		// end older than its launch's start is a stale callback.
		if !cmd.LaunchVerified || cmd.LaunchRef == SessionLaunch {
			break
		}
		// The accepted end time only moves forward: a later-arriving older end
		// cannot lower the cutoff that a restore is checked against.
		res, err := tx.ExecContext(ctx, `UPDATE adapter_launch SET ended_hook_at_ms = MAX(COALESCE(ended_hook_at_ms, 0), ?)
			WHERE principal_id = ? AND launch_ref = ? AND started_hook_at_ms <= ?`,
			cmd.HookAtMS, principal, cmd.LaunchRef, cmd.HookAtMS)
		if err != nil {
			return core.Result{}, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return okOrErr(out, err)
		}
		// A clean session end departs the member only when the manifest bound the launch
		// reference (launch_verified, independent of version and mode); any
		// other end is an observation.
		if live && cmd.LaunchVerified && cmd.LaunchRef != SessionLaunch {
			// Another process of the same session (a resumed copy) keeps it,
			// and its launch is current now.
			if otherAlive {
				if err := refreshMemberAdapterCapabilities(ctx, tx, principal, cmd.Profile.Adapter); err != nil {
					return core.Result{}, err
				}
				break
			}
			if err := endSession(ctx, tx, b, principal, now); err != nil {
				return core.Result{}, err
			}
			// A member that left is no longer available through its adapter.
			return okOrErr(out, refreshMemberAdapterCapabilities(ctx, tx, principal, cmd.Profile.Adapter))
		}
	}
	if live {
		if err := presenceChanged(ctx, tx, b.channel, principal, before, now); err != nil {
			return core.Result{}, err
		}
	}
	if live && cmd.WantOutput {
		switch cmd.Fact {
		case FactPromptSubmitted:
			if b.joinHintPending {
				if err := s.offerJoinHint(ctx, tx, principal, b, now, &out); err != nil {
					return core.Result{}, err
				}
			}
			if err := offerReach(ctx, tx, b, false, &out, now, &cmd); err != nil {
				return core.Result{}, err
			}
			if err := req.offerPending(ctx, tx, principal, b, cmd.Profile, cmd.LaunchRef, "prompt", &out, now); err != nil {
				return core.Result{}, err
			}
		case FactTurnFinishing:
			out.TurnEndLine, err = claimTurnEndNotice(ctx, tx, principal, b.channel, cmd, now)
			if err != nil {
				return core.Result{}, err
			}
		}
	}
	return OK(out)
}

func latestLaunch(ctx context.Context, tx store.Tx, principal int64) (string, error) {
	var ref string
	err := tx.QueryRowContext(ctx, `SELECT launch_ref FROM adapter_launch WHERE principal_id = ?
		ORDER BY ended_hook_at_ms IS NOT NULL, started_hook_at_ms DESC, rowid DESC LIMIT 1`, principal).Scan(&ref)
	return ref, err
}

// settleLaunches ends, at the time at, each open bound launch that can no
// longer be current beside launch: an earlier launch of the same process (a
// process runs one launch at a time, so its later start or end supersedes
// it) and a launch of another process that no longer runs (killed without
// an end). It reports whether a launch of another process still runs and
// whether it ended any launch. A launch whose start was never seen settles
// nothing.
func (s *Service) settleLaunches(ctx context.Context, tx store.Tx, principal int64, launch string, at int64, now time.Time) (alive, changed bool, err error) {
	if s.LaunchProcess == nil {
		return false, false, nil
	}
	own, ok := s.LaunchProcess(launch)
	if !ok {
		return false, false, nil
	}
	var started int64
	err = tx.QueryRowContext(ctx, `SELECT started_hook_at_ms FROM adapter_launch WHERE principal_id = ? AND launch_ref = ?`,
		principal, launch).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT launch_ref, started_hook_at_ms FROM adapter_launch
		WHERE principal_id = ? AND launch_ref <> ? AND ended_hook_at_ms IS NULL AND started_hook_at_ms <= ?`,
		principal, launch, at)
	if err != nil {
		return false, false, err
	}
	var gone []string
	for rows.Next() {
		var ref string
		var began int64
		if err := rows.Scan(&ref, &began); err != nil {
			rows.Close()
			return false, false, err
		}
		process, ok := s.LaunchProcess(ref)
		switch {
		case !ok:
		case process == own:
			if began < started {
				gone = append(gone, ref)
			}
		case s.LaunchAlive == nil:
		case s.LaunchAlive(ref, began):
			alive = true
		default:
			gone = append(gone, ref)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, false, err
	}
	for _, ref := range gone {
		if _, err := tx.ExecContext(ctx, `UPDATE adapter_launch SET ended_hook_at_ms = ?
			WHERE principal_id = ? AND launch_ref = ? AND ended_hook_at_ms IS NULL`, at, principal, ref); err != nil {
			return false, false, err
		}
		if err := endLaunchPublishRoutes(ctx, tx, principal, ref, now); err != nil {
			return false, false, err
		}
	}
	return alive, len(gone) > 0, nil
}

// endSession keeps the principal and its obligations so the next start can restore it.
func endSession(ctx context.Context, tx store.Tx, b hookBinding, principal int64, now time.Time) error {
	return endSessionBy(ctx, tx, b, principal, "", now)
}

// endSessionBy ends a session; by names the evidence when it is not the
// adapter's own end ("process": the member's host was proven gone).
func endSessionBy(ctx context.Context, tx store.Tx, b hookBinding, principal int64, by string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE binding SET state = 'departed', departed_at_ms = ?, departed_by_hook = 1 WHERE id = ?`,
		ms(now), b.id); err != nil {
		return err
	}
	if err := forgetHost(ctx, tx, principal); err != nil {
		return err
	}
	if err := rosterChange(ctx, tx, b.channel, principal, "departed"); err != nil {
		return err
	}
	detail := map[string]string{"alias": b.alias}
	if by != "" {
		detail["by"] = by
	}
	return audit(ctx, tx, "session_ended", "binding:"+strconv.FormatInt(b.id, 10), principal, detail, now)
}
