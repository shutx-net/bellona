package main

import (
	"strings"
	"testing"
)

// Re-review N-6c: a Run that is RecoveryRequired because the integration ref moved while the final
// checks ran has no Attempt of uncertain outcome, so bellona cancel ends it. The next: line says
// so, and it still says that the Run cannot be resumed in this milestone. The reviewer's probe of
// the README claim, ported: a final check moves the integration ref back by one commit.
func TestRecoveryRequiredHintNamesCancelAndCancelEndsTheRun(t *testing.T) {
	w := newWorld(t)
	mover := `"mover": {"argv": ["sh", "-c", "case \"$PWD\" in */final/*) ref=$(git for-each-ref --format='%(refname)' 'refs/bellona/runs/*/integration'); git update-ref \"$ref\" \"$(git rev-parse HEAD~1)\";; esac"]},
    "no-alpha":`
	repo := repoWith(t, strings.Replace(projectConfig("mover"), `"no-alpha":`, mover, 1))

	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", repo, "--trust-project", "request")
	id := requireState(t, r, 3, "RecoveryRequired")
	next := fact(t, r.stdout, "next")
	for _, want := range []string{
		"cannot resume it",
		"bellona inspect " + string(id),
		"bellona cancel " + string(id) + " ends the Run when no Attempt has an uncertain outcome",
	} {
		if !strings.Contains(next, want) {
			t.Errorf("the next: line does not say %q:\n%s", want, next)
		}
	}
	if got := fact(t, w.cli("status", string(id)).stdout, "state"); got != "RecoveryRequired" {
		t.Fatalf("status shows %q, want RecoveryRequired", got)
	}

	c := w.cli("cancel", string(id))
	if c.code != 0 {
		t.Fatalf("cancel exit status = %d, want 0\nstdout:\n%s\nstderr:\n%s", c.code, c.stdout, c.stderr)
	}
	if got := fact(t, w.cli("status", string(id)).stdout, "state"); got != "Cancelled" {
		t.Errorf("state = %q after cancel, want Cancelled", got)
	}
}
