//go:build conformance && darwin

package conformance

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Grok CLI runs against xAI's model with the owner's own sign-in, which
// lives in the real ~/.grok, so these runs make billed model calls (about 8)
// and need the real home. They touch only a scratch workspace: crosshall's
// hooks are the workspace's .grok/hooks/crosshall.json and its hall is the
// run's own state. Folder trust is turned off for the process instead of
// being recorded, and Claude Code compatibility is off, so the owner's
// ~/.claude hooks stay out of the run. The run uses the owner's default
// model: grok saves a --model choice as its default in ~/.grok/config.toml.

const grokTurnEndCheck = "real Grok CLI turns: a request sent during a turn, or before its prompt, continues the turn once at its Stop, and the session reads and answers it"

type grokEvent struct {
	Event      string `json:"hook_event_name"`
	Prompt     string `json:"promptId"`
	Reason     string `json:"reason"`
	StopActive bool   `json:"stop_hook_active"`
}

// requireGrok installs the grok-1 hooks for the grok on PATH: setup writes
// them into the run's home, recording the grok build, and the workspace gets
// the same file beside a probe that logs every callback.
func (c *conformance) requireGrok() string {
	c.t.Helper()
	if os.Getenv("CROSSHALL_CONFORMANCE_GROK") != "1" {
		c.t.Skip("set CROSSHALL_CONFORMANCE_GROK=1 to run real, billed Grok turns")
	}
	grok, err := exec.LookPath("grok")
	if err != nil {
		c.t.Skip("no grok binary on PATH")
	}
	setupEnv := append(c.base()[1:], "HOME="+c.home)
	setupEnv[0] = "PATH=" + filepath.Dir(grok) + ":/usr/bin:/bin"
	cmd := exec.Command(c.crosshall, "setup", "grok", "--apply")
	cmd.Env, cmd.Dir = setupEnv, c.home
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "grok: installed") {
		c.t.Fatalf("setup: %v\n%s", err, out)
	}
	installed, err := os.ReadFile(filepath.Join(c.home, ".grok", "hooks", "crosshall.json"))
	if err != nil {
		c.t.Fatal(err)
	}
	// Grok loads no project hooks from a repository git cannot open.
	if out, err := exec.Command("git", "init", "-q", c.repo).CombinedOutput(); err != nil {
		c.t.Fatalf("git init: %v\n%s", err, out)
	}
	probe := map[string][]map[string]any{}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "Stop"} {
		probe[event] = []map[string]any{{"hooks": []map[string]any{{"type": "command", "timeout": 5,
			"command": "/bin/sh", "args": []string{"-c", fmt.Sprintf("cat >> %s; printf '\\n' >> %s", c.grokLog(), c.grokLog())}}}}}
	}
	probeJSON, _ := json.Marshal(map[string]any{"hooks": probe})
	hooks := filepath.Join(c.repo, ".grok", "hooks")
	if err := os.MkdirAll(hooks, 0700); err != nil {
		c.t.Fatal(err)
	}
	for name, body := range map[string][]byte{"crosshall.json": installed, "probe.json": append(probeJSON, '\n')} {
		if err := os.WriteFile(filepath.Join(hooks, name), body, 0600); err != nil {
			c.t.Fatal(err)
		}
	}
	return grok
}

func (c *conformance) grokLog() string { return filepath.Join(c.root, "grok-events.jsonl") }

func (c *conformance) grokEvents() []grokEvent {
	file, err := os.Open(c.grokLog())
	if err != nil {
		return nil
	}
	defer file.Close()
	var out []grokEvent
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var e grokEvent
		if json.Unmarshal(scanner.Bytes(), &e) == nil && e.Event != "" {
			out = append(out, e)
		}
	}
	return out
}

// grokStops counts the Stops that end a turn, those of the session's exit
// left out; continued counts only those of a turn a Stop hook continued.
func (c *conformance) grokStops(continued bool) int {
	n := 0
	for _, e := range c.grokEvents() {
		if e.Event == "Stop" && e.Reason == "end_turn" && (!continued || e.StopActive) {
			n++
		}
	}
	return n
}

// grokEnv is the owner's environment for grok (its sign-in lives in the real
// home) without any other agent's session variables or terminal
// integrations, pointed at the run's hall and binary.
func (c *conformance) grokEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "CLAUDE") || strings.HasPrefix(name, "CODEX") || strings.HasPrefix(name, "ANTIGRAVITY") ||
			strings.HasPrefix(name, "GROK") || strings.HasPrefix(name, "CROSSHALL") || strings.HasPrefix(name, "HERDR") ||
			strings.HasPrefix(name, "CMUX") || name == "AI_AGENT" || name == "PATH" {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "PATH="+filepath.Dir(c.crosshall)+":"+os.Getenv("PATH"), "CROSSHALL_STATE_DIR="+c.state,
		"GROK_FOLDER_TRUST=0", "GROK_CLAUDE_HOOKS_ENABLED=0", "CMUX_GROK_HOOKS_DISABLED=1")
}

// startGrok opens an interactive grok on a pseudo-terminal in the workspace.
func (c *conformance) startGrok(grok string) *terminal {
	c.t.Helper()
	term := c.startOnPTY(exec.Command(grok, "--always-approve", "--no-memory", "--disable-web-search"), c.grokEnv())
	term.awaitWithin(time.Minute, "grok's prompt", func() bool {
		return strings.Contains(ansi.ReplaceAllString(term.text(), ""), "always-approve")
	})
	term.idle()
	return term
}

// grokTurn submits a prompt and waits until the turn's Stops are logged and
// the screen settles.
func (term *terminal) grokTurn(prompt string, stops int) {
	term.c.t.Helper()
	term.idle()
	before := term.c.grokStops(false)
	term.keys(prompt)
	time.Sleep(300 * time.Millisecond)
	term.keys("\r")
	deadline := time.Now().Add(3 * time.Minute)
	for term.c.grokStops(false) < before+stops {
		if time.Now().After(deadline) {
			var shape []string
			for _, e := range term.c.grokEvents() {
				shape = append(shape, fmt.Sprintf("%s(%s active=%v %s)", e.Event, e.Prompt, e.StopActive, e.Reason))
			}
			screen := ansi.ReplaceAllString(term.text(), "")
			if len(screen) > 4000 {
				screen = screen[len(screen)-4000:]
			}
			term.c.t.Fatalf("no %d Stop(s) after %q; callbacks %v\nscreen:\n%s", stops, prompt, shape, screen)
		}
		time.Sleep(100 * time.Millisecond)
	}
	term.idle()
}

// grokVersion is the grok build, as `grok --version` prints it:
// "grok 1.0.106 (<commit>) [stable]".
func grokVersion(t *testing.T, grok string) string {
	t.Helper()
	out, err := exec.Command(grok, "--version").Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) < 2 {
		t.Fatalf("grok --version: %v: %s", err, out)
	}
	return fields[1]
}

// grokRules names the run's own binary: grok's shell builds PATH from the
// login profile, where an installed crosshall may come first.
func (c *conformance) grokRules() string {
	return fmt.Sprintf("If a line starting with [crosshall] pending: appears, run `%[1]s read` in your shell, then for each request it shows run `%[1]s reply <id> \"done\"`; then answer me with the word ok.", c.crosshall)
}

func TestGrokInteractiveTurnEndConformance(t *testing.T) {
	world := func(t *testing.T) (*conformance, *terminal) {
		t.Helper()
		c := newConformance(t)
		grok := c.requireGrok()
		c.owner("owner", "start")
		c.owner("owner", "publish", "hall", "off")
		c.owner("owner", "channel", "create", "checkout")
		c.owner("owner", "channel", "default", "checkout", "--repo", c.repo)
		c.owner("owner", "adapter", "set", "grok", "--enabled", "on")
		c.claudeWriter("join", "checkout", "--as", "writer")
		c.importInteractiveTurnEnd("grok", grokVersion(t, grok), "tested", "bootstraps the exact profile this run measures")
		term := c.startGrok(grok)
		term.grokTurn("Reply with just the word hello.", 1)
		return c, term
	}
	pid := `(SELECT principal_id FROM binding WHERE alias = 'grok1')`
	replied := func(c *conformance, id int64) bool {
		return c.storeCount(`SELECT COUNT(*) FROM message WHERE in_reply_to = ?`, id) > 0
	}
	// A request sent during a turn continues it once at its Stop.
	continued := func(t *testing.T) string {
		c, term := world(t)
		turns := c.storeCount(`SELECT COUNT(*) FROM turn`)
		sent := make(chan sentAsk, 1)
		done := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		// Registered after the world's own cleanup, so it runs first: the
		// sender and its command end before the scratch roots go.
		t.Cleanup(func() { cancel(); <-done })
		go func() { defer close(done); sent <- c.askDuringNextTurn(ctx, turns, "@grok1") }()
		// The continued turn ends at a second Stop, which the hook lets pass.
		term.grokTurn("Run the shell command `sleep 5`, then reply with just the word slept. "+c.grokRules(), 2)
		var ask sentAsk
		select {
		case ask = <-sent:
		case <-time.After(2 * time.Minute):
			t.Fatal("the sender did not finish")
		}
		if ask.err != nil {
			t.Fatal(ask.err)
		}
		if !replied(c, ask.id) {
			t.Fatalf("request %d unanswered; screen:\n%s", ask.id, ansi.ReplaceAllString(term.text(), ""))
		}
		if n := c.storeCount(`SELECT COUNT(*) FROM turn_end_notice`); n != 1 {
			t.Errorf("%d turn-end claims, want 1", n)
		}
		if n := c.storeCount(`SELECT COUNT(*) FROM announcement WHERE via = 'turn_end' AND message_id = ? AND principal_id = `+pid, ask.id); n != 1 {
			t.Errorf("request %d claimed %d times at a Stop", ask.id, n)
		}
		if n := c.grokStops(true); n != 1 {
			t.Errorf("%d continued Stops, want 1", n)
		}
		return c.observedBuild("interactive")
	}
	// Grok gives the model nothing a prompt hook prints, so a request sent
	// before a prompt waits for that turn's Stop, which continues it once.
	beforePrompt := func(t *testing.T) string {
		c, term := world(t)
		id := c.claudeWriterSends("@grok1", "ask", "please answer done")
		term.grokTurn("Reply with just the word again. "+c.grokRules(), 2)
		if !replied(c, id) {
			t.Fatalf("request %d unanswered; screen:\n%s", id, ansi.ReplaceAllString(term.text(), ""))
		}
		if n := c.storeCount(`SELECT COUNT(*) FROM recipient WHERE message_id = ? AND picked_up_at_ms IS NOT NULL AND principal_id = `+pid, id); n != 1 {
			t.Errorf("request %d not picked up by @grok1", id)
		}
		if n := c.storeCount(`SELECT COUNT(*) FROM turn_end_notice`); n != 1 {
			t.Errorf("%d turn-end claims, want 1", n)
		}
		return c.observedBuild("interactive")
	}
	// The same prompt twice with nothing pending: two turns, no offer.
	repeated := func(t *testing.T) string {
		c, term := world(t)
		term.grokTurn("Reply with just the word same.", 1)
		term.grokTurn("Reply with just the word same.", 1)
		if n := c.storeCount(`SELECT COUNT(*) FROM turn`); n < 3 {
			t.Errorf("%d turns for three prompts", n)
		}
		if n := c.storeCount(`SELECT COUNT(*) FROM turn_end_notice`); n != 0 {
			t.Errorf("%d turn-end claims with nothing pending", n)
		}
		if n := c.grokStops(true); n != 0 {
			t.Errorf("%d continued Stops with nothing pending", n)
		}
		return c.observedBuild("interactive")
	}
	run := &evidenceRun{t: t}
	run.run("continued", continued)
	run.run("before prompt", beforePrompt)
	run.run("repeated prompt", repeated)
	version, write := run.evidenceBuild(os.Getenv("CROSSHALL_CONFORMANCE_OUT") != "")
	if !write {
		return
	}
	c := &conformance{t: t}
	t.Logf("evidence: %s", c.writeInteractiveEvidence("grok", grokTurnEndCheck, version))
}
