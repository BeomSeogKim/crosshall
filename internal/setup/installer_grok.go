package setup

import "path/filepath"

// grokInstaller installs Grok hooks in a file of their own in Grok's
// personal hooks directory, which Grok reads every *.json of. Grok has no
// home variable for that directory, so the home is always ~/.grok/hooks;
// setup creates it when Grok has not yet.
type grokInstaller struct{ baseInstaller }

func (grokInstaller) defaultHome(home string) string { return filepath.Join(home, ".grok", "hooks") }

func (grokInstaller) rulePath(hooks configTarget) string { return hooks.Path }

func (grokInstaller) trustHint() string {
	return "Grok runs personal hooks only in folders you trust: accept its folder trust prompt, or run /hooks-trust, in each project."
}

func (grokInstaller) ownsConfigDirs() bool { return true }
