//go:build e2e

package e2e

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A resumed session (claude --resume, codex resume) keeps its vendor
// session ID, and with it its member: under its old alias, also after a
// new session took a generated alias, and after the owner's bulk sweep of
// ended sessions. A member that left by hand or that the owner departed by
// name stays away, and its resumed start says why and how to rejoin.

// resumeProcess starts a process that stands for the resumed agent: a
// resumed Claude Code runs in a new process with its own PID.
func resumeProcess(t *testing.T) string {
	t.Helper()
	p := exec.CommandContext(t.Context(), "/bin/sleep", "60")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.Process.Kill()
		_ = p.Wait()
	})
	return strconv.Itoa(p.Process.Pid)
}

// bindingState is the state and alias of the session key's selected binding.
func bindingState(t *testing.T, db *sql.DB, vendor, key string) (state, alias string, byHook, byOwner bool) {
	t.Helper()
	err := db.QueryRow(`SELECT b.state, b.alias, b.departed_by_hook, b.departed_by_owner
		FROM principal_key k JOIN member_selection s ON s.principal_id = k.principal_id
		JOIN binding b ON b.id = s.binding_id WHERE k.vendor = ? AND k.key = ?`, vendor, key).
		Scan(&state, &alias, &byHook, &byOwner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return state, alias, byHook, byOwner
}

func awaitBinding(t *testing.T, db *sql.DB, vendor, key, want string) {
	t.Helper()
	for deadline := time.Now().Add(fixtureEventTimeout); ; time.Sleep(20 * time.Millisecond) {
		if state, _, _, _ := bindingState(t, db, vendor, key); state == want {
			return
		}
		if time.Now().After(deadline) {
			state, alias, byHook, byOwner := bindingState(t, db, vendor, key)
			t.Fatalf("%s:%s binding is %q @%s (by hook %v, by owner %v), want %q", vendor, key, state, alias, byHook, byOwner, want)
		}
	}
}

// startedAndEnded starts a Claude session in its own process and ends it
// cleanly: the member departs by its hook.
func startedAndEnded(t *testing.T, c claudeSession) string {
	t.Helper()
	got := c.startWithContext("startup")
	c.fireAndRecord("SessionEnd", "session_ended", map[string]any{"reason": "prompt_input_exit"})
	awaitBinding(t, c.w.db(), "claude", c.key, "departed")
	return got
}

func TestResumedClaudeSessionKeepsItsMember(t *testing.T) {
	t.Run("exit then resume", func(t *testing.T) {
		_, writer, c := m2World(t)
		if got := startedAndEnded(t, c); !strings.Contains(got, "@claude1") {
			t.Fatalf("the first start printed %q", got)
		}
		c.pid = resumeProcess(t)
		out := c.fire("SessionStart", map[string]any{"source": "resume"})
		c.waitForConsumption(time.Now().Add(fixtureEventTimeout))
		t.Logf("resumed start printed %q", out)
		if !rosterHas(t, writer, "claude1") {
			c.w.logDispatcher()
			t.Fatal("the resumed member is not back as @claude1")
		}
	})

	t.Run("alias of an ended member is kept for its resume", func(t *testing.T) {
		w, writer, c := m2World(t)
		startedAndEnded(t, c)
		// A new session in the same repository joins while the first is gone.
		other := claudeSession{w: w, key: c.key + "-new", pid: resumeProcess(t), repo: c.repo}
		if got := other.startWithContext("startup"); !strings.Contains(got, "@claude2") {
			t.Fatalf("the new session took the ended member's alias: %q", got)
		}
		c.pid = resumeProcess(t)
		c.fire("SessionStart", map[string]any{"source": "resume"})
		c.waitForConsumption(time.Now().Add(fixtureEventTimeout))
		if state, alias, _, _ := bindingState(t, w.db(), "claude", c.key); state != "live" || alias != "claude1" {
			t.Fatalf("the resumed member is %s @%s, want live @claude1", state, alias)
		}
		for _, alias := range []string{"claude1", "claude2"} {
			if !rosterHas(t, writer, alias) {
				t.Fatalf("@%s is not live", alias)
			}
		}
	})

	t.Run("resume after the alias was taken by name", func(t *testing.T) {
		w, writer, c := m2World(t)
		startedAndEnded(t, c)
		// An explicit join --as may still take a held alias.
		w.member().must("join", "checkout", "--as", "claude1")
		c.pid = resumeProcess(t)
		got := c.startWithContext("resume")
		if !strings.Contains(got, "You are @claude2 in #checkout") {
			t.Fatalf("the resume that came back under another alias printed %q", got)
		}
		if !rosterHas(t, writer, "claude2") {
			t.Fatal("the resumed member is not live as @claude2")
		}
	})

	t.Run("resume after the owner departed the member by name", func(t *testing.T) {
		w, writer, c := m2World(t)
		c.startWithContext("startup")
		owner := w.owner()
		row := liveDepartureBinding(t, owner, "claude1")
		owner.must("owner", "depart", strconv.FormatInt(row.ID, 10), "--seen", row.Token)
		c.pid = resumeProcess(t)
		got := c.startWithContext("resume")
		if !strings.Contains(got, "@claude1, but the owner removed it from #checkout") || !strings.Contains(got, "`crosshall join checkout`") {
			t.Fatalf("the resumed start of a departed member printed %q", got)
		}
		if rosterHas(t, writer, "claude1") {
			t.Fatal("a member the owner departed came back on resume")
		}
	})

	t.Run("resume after leaving by hand", func(t *testing.T) {
		w, writer, c := m2World(t)
		c.startWithContext("startup")
		(&participant{w: w, extra: []string{"CLAUDE_CODE_SESSION_ID=" + c.key}}).must("leave")
		c.fire("SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		c.pid = resumeProcess(t)
		got := c.startWithContext("resume")
		if !strings.Contains(got, "@claude1, but it left #checkout by hand") || !strings.Contains(got, "`crosshall join checkout`") {
			t.Fatalf("the resumed start of a member that left printed %q", got)
		}
		if rosterHas(t, writer, "claude1") {
			t.Fatal("a member that left came back on resume")
		}
	})

	t.Run("resume whose start was missed", func(t *testing.T) {
		_, writer, c := m2World(t)
		startedAndEnded(t, c)
		// The resumed start never reached the hall: the resumed process's
		// first prompt brings the member back.
		resumed := exec.CommandContext(t.Context(), "/bin/sh", "-c", `CLAUDE_PID=$$ "$0" hook claude UserPromptSubmit; exit $?`, c.w.binaryPath())
		payload, err := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": c.key, "cwd": c.repo, "prompt_id": "resumed"})
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(fixtureEventTimeout); !rosterHas(t, writer, "claude1"); {
			if time.Now().After(deadline) {
				state, alias, byHook, byOwner := bindingState(t, c.w.db(), "claude", c.key)
				c.w.logDispatcher()
				t.Fatalf("the first prompt of a resume whose start was missed did not bring the member back: %s @%s %v %v, counter %q",
					state, alias, byHook, byOwner, c.lastCounter())
			}
			cmd := *resumed
			var stderr bytes.Buffer
			cmd.Stdin, cmd.Stderr, cmd.Dir = bytes.NewReader(payload), &stderr, c.repo
			cmd.Env = append(c.w.baseEnv(), "CLAUDE_CODE_SESSION_ID="+c.key)
			if err := cmd.Run(); err != nil || stderr.Len() != 0 {
				t.Fatalf("resumed prompt hook: %v, stderr %q", err, stderr.String())
			}
			c.waitForConsumption(deadline)
		}
	})
}

// codexSession fires the installed Codex hooks of one thread.
type codexSession struct {
	w      *world
	thread string
	repo   string
}

func (c codexSession) fire(event string, fields map[string]any) string {
	c.w.t.Helper()
	payload := map[string]any{"hook_event_name": event, "session_id": c.thread, "cwd": c.repo}
	for k, v := range fields {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		c.w.t.Fatal(err)
	}
	cmd := exec.CommandContext(c.w.t.Context(), c.w.binaryPath(), "hook", "codex", event)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.Dir = bytes.NewReader(raw), &stdout, &stderr, c.repo
	cmd.Env = append(c.w.baseEnv(), "CODEX_THREAD_ID="+c.thread)
	if err := cmd.Run(); err != nil || stderr.Len() != 0 {
		c.w.t.Fatalf("hook codex %s: %v, stderr %q", event, err, stderr.String())
	}
	return stdout.String()
}

// fireUntil fires a hook until the thread's binding is in the wanted state,
// and returns the context the last callback printed.
func (c codexSession) fireUntil(event string, fields map[string]any, want string, alias string) string {
	c.w.t.Helper()
	db := c.w.db()
	for deadline := time.Now().Add(fixtureEventTimeout); ; time.Sleep(20 * time.Millisecond) {
		out := c.fire(event, fields)
		if state, got, _, _ := bindingState(c.w.t, db, "codex", c.thread); state == want && (alias == "" || got == alias) {
			if out == "" {
				return ""
			}
			return hostContext(c.w.t, out)
		}
		if time.Now().After(deadline) {
			state, got, byHook, byOwner := bindingState(c.w.t, db, "codex", c.thread)
			c.w.logDispatcher()
			c.w.t.Fatalf("codex %s: binding %q @%s (by hook %v, by owner %v), want %q @%s", event, state, got, byHook, byOwner, want, alias)
		}
	}
}

func codexWorld(t *testing.T) (*world, *participant, codexSession) {
	w, writer, c := m2World(t)
	w.owner().must("owner", "adapter", "set", "codex", "--enabled", "on")
	return w, writer, codexSession{w: w, thread: "synthetic-codex-thread", repo: c.repo}
}

// sessionEndedObserved waits for the thread's committed session end.
func sessionEndedObserved(t *testing.T, c codexSession) {
	t.Helper()
	for deadline := time.Now().Add(fixtureEventTimeout); ; time.Sleep(20 * time.Millisecond) {
		var n int
		if err := c.w.db().QueryRow(`SELECT COUNT(*) FROM observation o JOIN principal_key k ON k.principal_id = o.principal_id
			WHERE k.vendor = 'codex' AND k.key = ? AND o.kind = 'session_ended'`, c.thread).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the Codex session end was not recorded")
		}
		c.fire("SessionEnd", map[string]any{"reason": "exit"})
	}
}

func TestResumedCodexThreadKeepsItsMember(t *testing.T) {
	t.Run("exit then resume", func(t *testing.T) {
		_, writer, c := codexWorld(t)
		c.fireUntil("SessionStart", map[string]any{"source": "startup"}, "live", "codex1")
		c.fire("SessionEnd", map[string]any{"reason": "exit"})
		sessionEndedObserved(t, c)
		// A Codex end does not depart its member; the resume finds it live.
		c.fireUntil("SessionStart", map[string]any{"source": "resume"}, "live", "codex1")
		if !rosterHas(t, writer, "codex1") {
			t.Fatal("@codex1 is not live after the resume")
		}
	})

	t.Run("resume after the owner swept ended sessions", func(t *testing.T) {
		w, writer, c := codexWorld(t)
		c.fireUntil("SessionStart", map[string]any{"source": "startup"}, "live", "codex1")
		sessionEndedObserved(t, c)
		ageEndedSession(t, w, "codex", c.thread)
		swept := w.owner().must("owner", "depart", "--ended")
		if !strings.Contains(swept.stdout, "codex1") {
			t.Fatalf("the sweep departed nobody: %s", swept.stdout)
		}
		awaitBinding(t, w.db(), "codex", c.thread, "departed")
		// Migration 038 reads swept bindings from this record.
		var recorded int
		if err := w.db().QueryRow(`SELECT COUNT(*) FROM op, json_each(op.result, '$.data.departed') d
			WHERE op.scope = 'owner:depart-ended' AND json_extract(d.value, '$.binding_id') =
				(SELECT b.id FROM binding b JOIN principal_key k ON k.principal_id = b.principal_id WHERE k.key = ?)`, c.thread).Scan(&recorded); err != nil || recorded != 1 {
			t.Fatalf("the sweep's operation record names the binding %d times (%v)", recorded, err)
		}
		// A new thread joins meanwhile: the swept member's alias is held.
		other := codexSession{w: w, thread: c.thread + "-new", repo: c.repo}
		other.fireUntil("SessionStart", map[string]any{"source": "startup"}, "live", "codex2")
		c.fireUntil("SessionStart", map[string]any{"source": "resume"}, "live", "codex1")
		if !rosterHas(t, writer, "codex1") {
			t.Fatal("the swept member did not come back on resume")
		}
	})
}

// ageEndedSession moves a member's session end and everything seen from it
// back past the sweep's 12 hours, as if it ended yesterday.
func ageEndedSession(t *testing.T, w *world, vendor, key string) {
	t.Helper()
	writable, err := sql.Open("sqlite", "file:"+filepath.Join(w.state, "store.sqlite3")+"?mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer writable.Close()
	shift := int64(13 * time.Hour / time.Millisecond)
	principal := `(SELECT principal_id FROM principal_key WHERE vendor = ? AND key = ?)`
	for _, q := range []string{
		`UPDATE publish_route SET updated_at_ms = updated_at_ms - ? WHERE binding_id IN (SELECT id FROM binding WHERE principal_id = ` + principal + `)`,
		`UPDATE observation SET observed_at_ms = observed_at_ms - ? WHERE principal_id = ` + principal,
		`UPDATE binding SET joined_at_ms = joined_at_ms - ? WHERE principal_id = ` + principal,
	} {
		if _, err := writable.Exec(q, shift, vendor, key); err != nil {
			t.Fatal(err)
		}
	}
}
