package domain

import (
	"errors"
	"fmt"
	"regexp"
)

// ErrInvalidCommandName is wrapped by the error of ValidateCommandName.
var ErrInvalidCommandName = errors.New("invalid command name")

// CommandNamePattern is the regular expression, as text, that every command
// name matches. It is the single definition of a command name: the keys of
// commands in bellona.json, and the values of requiredChecks, workspace.setup,
// allowedCommands and a plan's verificationRefs are such names (SPEC §14,
// R-CFG-02). Configuration messages quote it.
const CommandNamePattern = `^[a-z0-9][a-z0-9._-]{0,63}$`

var commandNameRegexp = regexp.MustCompile(CommandNamePattern)

// ValidateCommandName reports whether name is a command name: a lowercase
// letter or digit, then up to 63 lowercase letters, digits, '.', '_' or '-'.
// The error wraps ErrInvalidCommandName.
func ValidateCommandName(name string) error {
	if commandNameRegexp.MatchString(name) {
		return nil
	}
	if len(name) > 80 {
		name = name[:80] + "..."
	}
	return fmt.Errorf("%w: %q does not match %s", ErrInvalidCommandName, name, CommandNamePattern)
}
