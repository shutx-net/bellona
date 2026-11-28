package claudecode

import (
	"slices"
	"strconv"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
)

// bgWaitCeilingEnv is the variable that bounds how long the host waits for
// background work after its final answer. The adapter sets it to the Turn
// timeout, so that the host's own limit never outlasts the Turn (SPEC §11.2).
// It is the only variable that the adapter sets itself.
const bgWaitCeilingEnv = "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"

// baselineEnv are the variables that the adapter passes from Bellona's
// environment when they are set: what the host needs to run, find its
// configuration and talk to its service through a proxy.
//
// The ANTHROPIC_* and the other CLAUDE_CODE_* variables are not inherited. They
// can override the model, the effort level or the credentials of a run, so an
// inherited environment would make the requested values unreliable (SPEC §11,
// Environment). A user who needs one of them names it in agents.<role>.env.
var baselineEnv = []string{
	"HOME", "PATH", "SHELL", "USER", "LOGNAME",
	"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "TZ", "TMPDIR",
	"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"CLAUDE_CONFIG_DIR",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NIX_SSL_CERT_FILE",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
}

// ownedEnv are the variables that the adapter sets itself. A role's env must not
// name one (agent.Description.OwnedEnv).
var ownedEnv = []string{bgWaitCeilingEnv}

// buildEnv returns the complete environment of the host process, as NAME=value
// entries, and the sorted names in it. It is built from nothing: the process
// gets exactly the baseline variables that are set, the variables that the
// request names and that are set, and the wait ceiling when a Turn timeout is
// set. A name that is listed twice is passed once, and the variable that the
// adapter sets itself takes precedence over a request that names it.
//
// Only the names go to the Launch and the records. A value never leaves the
// list that the process gets (R-RUN-07, R-WS-05).
func buildEnv(req agent.Request, lookup func(string) (string, bool)) (env, names []string) {
	values := map[string]string{}
	add := func(name string) {
		if _, done := values[name]; done || slices.Contains(ownedEnv, name) {
			return
		}
		if v, ok := lookup(name); ok {
			values[name] = v
		}
	}
	for _, name := range baselineEnv {
		add(name)
	}
	for _, name := range req.Env {
		add(name)
	}
	if req.Timeouts.Turn > 0 {
		values[bgWaitCeilingEnv] = bgWaitCeiling(req.Timeouts.Turn)
	}
	names = make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	env = make([]string, 0, len(names))
	for _, name := range names {
		env = append(env, name+"="+values[name])
	}
	return env, names
}

// bgWaitCeiling is the value of the wait ceiling for a Turn timeout: the timeout
// in milliseconds, and at least 1, because the host may read 0 as no limit.
func bgWaitCeiling(turn time.Duration) string {
	return strconv.FormatInt(max(1, turn.Milliseconds()), 10)
}
