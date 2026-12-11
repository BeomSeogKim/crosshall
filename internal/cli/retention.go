package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/BeomSeogKim/crosshall/internal/core"
	"github.com/BeomSeogKim/crosshall/internal/domain"
)

const retentionUsage = "usage: crosshall owner retention [set <duration> | off]"

func runOwnerRetention(ctx context.Context, env Env, opts options, args []string, stdout, stderr io.Writer) core.ExitCode {
	o := outputs{json: opts.json, stdout: stdout, stderr: stderr}
	cmd, err := parseOwnerRetention(args[1:])
	if err != nil {
		return o.usage(err.Error())
	}
	call := Call{Owner: true, Command: cmd}
	if cmd.Action != "" {
		call.OpKey = opKey(env, opts)
	}
	if env.Start != nil {
		if err := env.Start(ctx); err != nil {
			return render(opts, cmd, domain.Fail(core.ExitUnavailable, core.CodeUnsent,
				"dispatcher could not start: "+err.Error(), "crosshall owner start"), stdout, stderr)
		}
	}
	return send(ctx, env, opts, call, stdout, stderr)
}

func parseOwnerRetention(args []string) (domain.OwnerRetention, error) {
	switch {
	case len(args) == 0:
		return domain.OwnerRetention{}, nil
	case len(args) == 1 && args[0] == "off":
		return domain.OwnerRetention{Action: "off"}, nil
	case len(args) == 2 && args[0] == "set":
		d, err := domain.ParseRetention(args[1])
		if err != nil {
			return domain.OwnerRetention{}, err
		}
		return domain.OwnerRetention{Action: "set", MS: d.Milliseconds()}, nil
	}
	return domain.OwnerRetention{}, errors.New(retentionUsage)
}

func renderOwnerRetention(data []byte, w io.Writer) error {
	var r domain.OwnerRetentionResult
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	if r.Off {
		fmt.Fprintln(w, "Message retention is off: the hall keeps every message.")
	} else {
		fmt.Fprintf(w, "Message retention is %s: once a day the hall deletes each finished thread whose last activity is older than %s.\n", r.Duration, r.Duration)
		fmt.Fprintln(w, "Open requests, owed replies and messages a live member has not read are kept. Deleted messages cannot be recovered.")
	}
	if r.ExpiredThrough > 0 {
		fmt.Fprintf(w, "Expired messages up to #%d have been deleted.\n", r.ExpiredThrough)
	}
	return nil
}
