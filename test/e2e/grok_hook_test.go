//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newGrokWorld adds Grok to a setup world: its CLI probe, printing what
// Grok 1.0.106 prints, and the owner's own hook file beside the one setup
// adds when ownHooks is set.
func newGrokWorld(t *testing.T, ownHooks bool) (*setupWorld, string) {
	t.Helper()
	f := newSetupWorld(t)
	probe := "#!/bin/sh\n[ \"$1\" = --version ] || exit 9\nprintf 'grok 1.0.106 (f5c6f2a85b5a) [stable]\\n'\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.executable), "grok"), []byte(probe), 0700); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(f.home, ".grok", "hooks")
	f.paths["grok"] = filepath.Join(hooks, "crosshall.json")
	if ownHooks {
		if err := os.MkdirAll(hooks, 0700); err != nil {
			t.Fatal(err)
		}
		own := "{\"hooks\":{\"SessionStart\":[{\"hooks\":[{\"type\":\"command\",\"command\":\"owner-hook\"}]}]}}\n"
		if err := os.WriteFile(filepath.Join(hooks, "owner.json"), []byte(own), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return f, hooks
}

// invokeGrok runs the installed Grok hook for event with the fields Grok
// sends, the event and session in both of its spellings, and the variables
// its hook runner sets.
func (f *setupWorld) invokeGrok(repo, session, event string, fields map[string]any) string {
	f.t.Helper()
	hook := setupHookFor(f.t, readSetupFile(f.t, f.paths["grok"]), event)
	if hook.Command != f.executable || !slices.Equal(hook.Args, []string{"hook", "grok", event}) || hook.Timeout != 1 {
		f.t.Fatalf("grok %s hook: %+v", event, hook)
	}
	input := map[string]any{"hook_event_name": event, "hookEventName": strings.ToLower(event), "session_id": session,
		"sessionId": session, "cwd": repo, "workspaceRoot": repo, "permissionMode": "default"}
	for k, v := range fields {
		input[k] = v
	}
	payload, err := json.Marshal(input)
	if err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.CommandContext(f.t.Context(), hook.Command, hook.Args...)
	var stdout, stderr bytes.Buffer
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = repo, bytes.NewReader(payload), &stdout, &stderr
	cmd.Env = append(slices.Clone(f.env), "GROK_SESSION_ID="+session, "GROK_HOOK_EVENT="+strings.ToLower(event),
		"GROK_WORKSPACE_ROOT="+repo, "CLAUDE_PROJECT_DIR="+repo)
	if err := cmd.Run(); err != nil || stderr.Len() != 0 {
		f.t.Fatalf("invoke grok %s: %v, stderr %q", event, err, stderr.String())
	}
	return stdout.String()
}

// Setup installs Grok's hooks in a file of their own beside the owner's,
// a Grok session enrolls at its start without anything printed for the
// model, its member commands identify it, its turns are observed, and
// uninstall removes only what setup added.
func TestGrokSetupEnrollsIdentifiesAndUninstalls(t *testing.T) {
	for _, ownHooks := range []bool{true, false} {
		t.Run(fmt.Sprintf("own hooks %t", ownHooks), func(t *testing.T) {
			f, hooks := newGrokWorld(t, ownHooks)
			var before []byte
			if ownHooks {
				before = readSetupFile(t, filepath.Join(hooks, "owner.json")).bytes
			}
			if got := f.apply("", "setup", "grok", "--apply"); !strings.Contains(got.stdout, `"outcome":"installed"`) {
				t.Fatalf("setup: %s", got.stdout)
			}
			status := f.apply("", "setup", "status").stdout
			if !strings.Contains(status, `"adapter":"grok","name":"Grok"`) || !strings.Contains(status, `"install":"installed"`) {
				t.Fatalf("status: %s", status)
			}
			var installed struct {
				Hooks map[string][]struct {
					Matcher string      `json:"matcher"`
					Hooks   []setupHook `json:"hooks"`
				} `json:"hooks"`
			}
			if err := json.Unmarshal(readSetupFile(t, f.paths["grok"]).bytes, &installed); err != nil || len(installed.Hooks) != 5 {
				t.Fatalf("installed hooks: %+v (%v)", installed, err)
			}
			for _, event := range []string{"SessionStart", "UserPromptSubmit", "Stop", "StopFailure", "SessionEnd"} {
				if groups := installed.Hooks[event]; len(groups) != 1 || groups[0].Matcher != "" || len(groups[0].Hooks) != 1 {
					t.Errorf("%s hooks: %+v", event, groups)
				}
			}

			repo := f.enrollmentRepo()
			session := setupSessionPrefix + "grok"
			deadline := time.Now().Add(fixtureEventTimeout)
			for !strings.Contains(f.enrollmentEvidence("grok"), "live binding") {
				if out := f.invokeGrok(repo, session, "SessionStart", map[string]any{"source": "new"}); out != "" {
					t.Fatalf("SessionStart printed %q, which Grok would not show the model", out)
				}
				f.waitEnrollmentPackets("grok", "SessionStart", time.Now().Add(fixtureEventTimeout))
				if time.Now().After(deadline) {
					t.Fatalf("Grok session did not enroll: %s; last counter %q", f.enrollmentEvidence("grok"), f.hookCounter("grok", "SessionStart"))
				}
			}
			member := &participant{w: f.world, extra: []string{"GROK_SESSION_ID=" + session, "GROK_AGENT=1"}}
			if whoami := member.must("whoami"); whoami.obj["vendor"] != "grok" || whoami.obj["enrollment"] != "enrolled" {
				t.Fatalf("Grok session identified as %v", whoami.obj)
			}

			writer := f.member()
			writer.must("join", "setup-check", "--as", "writer")
			id := strconv.FormatInt(num(t, writer.must("ask", "@grok1", "a request for Grok"), "id"), 10)
			// Grok discards what an allowed prompt's hook prints, so the
			// prompt offers nothing; and a turn end of a build no conformance
			// run measured does not continue the turn.
			const turn = "9126b63e-a571-4df8-99da-f7ef47f1ac42"
			if out := f.invokeGrok(repo, session, "UserPromptSubmit", map[string]any{"promptId": turn, "prompt": "private prompt"}); out != "" {
				t.Fatalf("UserPromptSubmit printed %q", out)
			}
			if out := f.invokeGrok(repo, session, "Stop", map[string]any{"promptId": turn, "reason": "end_turn",
				"stop_hook_active": false, "stopHookActive": false}); out != "" {
				t.Fatalf("an unmeasured build's Stop printed %q", out)
			}
			if out := f.invokeGrok(repo, session, "Stop", map[string]any{"reason": "shutdown", "stop_hook_active": false}); out != "" {
				t.Fatalf("the session-end Stop printed %q", out)
			}
			if got := f.hookCounter("grok", "Stop"); strings.Contains(got, "refused") {
				t.Fatalf("the session-end Stop was refused: %q", got)
			}
			if got := member.must("read").stdout; !strings.Contains(got, "a request for Grok") {
				t.Fatalf("the Grok member did not read the request: %s", got)
			}
			member.must("reply", id, "done")
			if got := writer.must("read").stdout; !strings.Contains(got, "done") {
				t.Fatalf("the writer did not get the reply: %s", got)
			}
			if doctor := f.apply("", "owner", "doctor").stdout; !strings.Contains(doctor, `"adapter":"grok"`) {
				t.Fatalf("doctor does not list Grok: %s", doctor)
			}

			f.apply("", "uninstall", "grok", "--apply")
			if _, err := os.Lstat(f.paths["grok"]); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("uninstall left the Grok hooks file: %v", err)
			}
			if ownHooks {
				if got := readSetupFile(t, filepath.Join(hooks, "owner.json")).bytes; !bytes.Equal(got, before) {
					t.Fatalf("uninstall changed the owner's hooks: %s", got)
				}
			} else if _, err := os.Lstat(filepath.Join(f.home, ".grok")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("uninstall left the directories setup created: %v", err)
			}
		})
	}
}
