package hook

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BeomSeogKim/crosshall/internal/wire"
)

// grokPayload is a Grok 1.0.106 callback as observed: camelCase fields with
// Claude's snake_case aliases, the event in both spellings.
func grokPayload(event string, fields map[string]any) string {
	snake := map[string]string{"SessionStart": "session_start", "UserPromptSubmit": "user_prompt_submit",
		"Stop": "stop", "StopFailure": "stop_failure", "SessionEnd": "session_end"}[event]
	input := map[string]any{
		"hookEventName": snake, "hook_event_name": event,
		"sessionId": grokSession, "session_id": grokSession,
		"cwd": "/work/repo", "workspaceRoot": "/work/repo",
		"timestamp": "2026-12-09T05:22:20.874723+00:00", "permissionMode": "default", "permission_mode": "default",
	}
	for k, v := range fields {
		if v == nil {
			delete(input, k)
		} else {
			input[k] = v
		}
	}
	raw, _ := json.Marshal(input)
	return string(raw)
}

const (
	grokSession = "01a25940-adbc-7623-ade2-8b82327f604e"
	grokPrompt  = "9126b63e-a571-4df8-99da-f7ef47f1ac42"
)

func grokLookup(extra map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		if v, ok := extra[key]; ok {
			return v, true
		}
		switch key {
		case "GROK_SESSION_ID":
			return grokSession, true
		case "GROK_AGENT":
			return "1", true
		}
		return "", false
	}
}

func TestGrokCallbacksReadTheObservedPayloads(t *testing.T) {
	m, ok := loadManifest("grok")
	if !ok {
		t.Fatal("Grok manifest unavailable")
	}
	for _, test := range []struct {
		name, event string
		fields      map[string]any
		check       func(t *testing.T, e event)
		want        error
	}{
		{name: "start", event: "SessionStart", fields: map[string]any{"source": "new"}, check: func(t *testing.T, e event) {
			if !e.Start || e.CWD != "/work/repo" || e.Source != "startup" || e.TurnRef != "" {
				t.Errorf("start: %+v", e)
			}
		}},
		{name: "resumed start", event: "SessionStart", fields: map[string]any{"source": "load"}, check: func(t *testing.T, e event) {
			if !e.Start || e.Source != "startup" {
				t.Errorf("resumed start: %+v", e)
			}
		}},
		{name: "prompt", event: "UserPromptSubmit", fields: map[string]any{"promptId": grokPrompt, "prompt": "private prompt"},
			check: func(t *testing.T, e event) {
				if e.Fact != wire.HookPromptSubmitted || e.TurnRef != grokPrompt || e.receipt != "" || e.EventRef != grokPrompt+":UserPromptSubmit" {
					t.Errorf("prompt: %+v", e)
				}
			}},
		{name: "prompt without a turn", event: "UserPromptSubmit", want: errHookInput},
		{name: "turn end", event: "Stop",
			fields: map[string]any{"promptId": grokPrompt, "reason": "end_turn", "stopHookActive": false, "stop_hook_active": false},
			check: func(t *testing.T, e event) {
				if e.Fact != wire.HookTurnFinishing || e.TurnRef != grokPrompt || e.stopActive != "false" {
					t.Errorf("turn end: %+v", e)
				}
			}},
		{name: "continued turn end", event: "Stop",
			fields: map[string]any{"promptId": grokPrompt, "reason": "end_turn", "stopHookActive": true, "stop_hook_active": true},
			check: func(t *testing.T, e event) {
				if e.stopActive != "true" {
					t.Errorf("continued turn end: %+v", e)
				}
			}},
		// Grok fires an observe-only Stop as the session ends; it names no
		// turn and is not a boundary.
		{name: "session-end Stop", event: "Stop", fields: map[string]any{"reason": "shutdown", "stop_hook_active": false}, want: errHookSkip},
		{name: "failed turn", event: "StopFailure", fields: map[string]any{"promptId": grokPrompt, "error": "rate_limit"},
			check: func(t *testing.T, e event) {
				if e.Fact != wire.HookTurnFinishing || e.TurnRef != grokPrompt || e.stopActive != "" {
					t.Errorf("failed turn: %+v", e)
				}
			}},
		{name: "session end", event: "SessionEnd", fields: map[string]any{"reason": "shutdown"}, check: func(t *testing.T, e event) {
			if e.Fact != wire.HookSessionEnded || e.Reason != "shutdown" {
				t.Errorf("session end: %+v", e)
			}
		}},
		{name: "other event", event: "SessionEnd", fields: map[string]any{"hook_event_name": "Stop"}, want: errHookInput},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec, ok := m.event(test.event)
			if !ok {
				t.Fatalf("%s is not declared", test.event)
			}
			fields := test.fields
			if test.event == "UserPromptSubmit" && fields == nil {
				fields = map[string]any{}
			}
			e, err := parseEvent(strings.NewReader(grokPayload(test.event, fields)), m, spec, grokLookup(nil))
			if !errors.Is(err, test.want) {
				t.Fatalf("parse %s: %+v, error %v, want %v", test.event, e, err, test.want)
			}
			if err != nil {
				return
			}
			if e.Identity.Vendor != "grok" || e.Identity.Key != grokSession {
				t.Errorf("identity %+v", e.Identity)
			}
			test.check(t, e)
		})
	}
}

// A Grok session runs the hooks of ~/.claude/settings.json too. The Claude
// adapter's hooks must not take such a session for a Claude Code one, nor
// may Grok's hooks claim another session.
func TestGrokAndClaudeHooksKeepToTheirOwnSessions(t *testing.T) {
	claude, _ := loadManifest("claude")
	spec, _ := claude.event("SessionStart")
	payload := grokPayload("SessionStart", map[string]any{"source": "new"})
	if e, err := parseEvent(strings.NewReader(payload), claude, spec, grokLookup(nil)); !errors.Is(err, errHookIdentity) {
		t.Fatalf("the Claude hook took a Grok session: %+v, %v", e, err)
	}
	grok, _ := loadManifest("grok")
	spec, _ = grok.event("SessionStart")
	if e, err := parseEvent(strings.NewReader(payload), grok, spec, grokLookup(map[string]string{"GROK_SESSION_ID": "another"})); !errors.Is(err, errHookIdentity) {
		t.Fatalf("a Grok hook claimed another session: %+v, %v", e, err)
	}
}

// Grok gives the model nothing an allowed prompt's or a start's hook
// prints, so crosshall prints nothing there and never counts it shown;
// only a turn end's block reaches the model.
func TestGrokOffersWorkOnlyAtTheTurnEnd(t *testing.T) {
	m, _ := loadManifest("grok")
	offer := &wire.HookOfferReceipt{OfferID: 4, Nonce: "n"}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "StopFailure", "SessionEnd"} {
		spec, _ := m.event(event)
		if noticeBoundary(spec) || joinHintBoundary(spec) {
			t.Errorf("%s is a notice boundary", event)
		}
		frame, err := present(spec, wire.HookResult{Enrollment: "joined", Hint: "member rules", PendingLine: "[crosshall] pending: 4",
			OfferReceipt: offer, ReachLine: "reach"})
		if err != nil || len(frame.data) != 0 || frame.offer != nil {
			t.Errorf("%s printed %q (offer %+v, error %v)", event, frame.data, frame.offer, err)
		}
	}
	spec, _ := m.event("Stop")
	frame, err := present(spec, wire.HookResult{TurnEndLine: "[crosshall] pending: 4"})
	if err != nil || string(frame.data) != "{\"decision\":\"block\",\"reason\":\"[crosshall] pending: 4\"}\n" {
		t.Fatalf("turn end output: %q, %v", frame.data, err)
	}
	var out strings.Builder
	Run(time.Now(), []string{"grok", "Stop"}, strings.NewReader("{}"), &out, func() (Paths, error) {
		return Paths{}, errors.New("no dispatcher")
	})
	if out.Len() != 0 {
		t.Fatalf("no-op output: %q", out.String())
	}
}
