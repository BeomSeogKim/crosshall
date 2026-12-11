package cli

import (
	"strings"
	"testing"

	"github.com/BeomSeogKim/crosshall/internal/domain"
)

func TestParseOwnerRetention(t *testing.T) {
	for args, want := range map[string]domain.OwnerRetention{
		"":        {},
		"off":     {Action: "off"},
		"set 12h": {Action: "set", MS: 12 * 3600 * 1000},
		"set 30d": {Action: "set", MS: 30 * 24 * 3600 * 1000},
	} {
		got, err := parseOwnerRetention(strings.Fields(args))
		if err != nil || got != want {
			t.Errorf("owner retention %q = %+v, %v; want %+v", args, got, err, want)
		}
	}
	for _, args := range []string{"on", "set", "set 0d", "set 30m", "set soon", "off now", "set 1d 2d"} {
		if _, err := parseOwnerRetention(strings.Fields(args)); err == nil {
			t.Errorf("owner retention %q was accepted", args)
		}
	}
}
