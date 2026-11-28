package agent

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/domain"
)

// The values of the role settings that this package checks. They mirror the
// values of the configuration (SPEC §14), which package config owns; this
// package does not import it.
const (
	// SubagentsNone: the role may not delegate to host subagents. It is the
	// default.
	SubagentsNone = "none"
	// SubagentsReadOnly: the role may delegate read-only investigation.
	SubagentsReadOnly = "readOnly"
	// ScopeDetect: the engine inspects the change set after the Turn. It is the
	// default.
	ScopeDetect = "detect"
	// ScopeHost: the adapter also generates host permission rules.
	ScopeHost = "host"
)

// RoleSettings are the settings of one role that a runtime has to accept. The
// engine builds them from agents.<role> of the effective configuration and the
// frozen role definition. A zero field means that the setting is absent.
type RoleSettings struct {
	// Runtime is the adapter name that the role asks for. Empty means the
	// runtime that the engine has.
	Runtime string
	// Customization is the requested host customization. Empty means the
	// default of the role (ResolveCustomization).
	Customization domain.Customization
	// Subagents is SubagentsNone or SubagentsReadOnly, or empty.
	Subagents string
	// ScopeEnforcement is ScopeDetect or ScopeHost, or empty.
	ScopeEnforcement string
	// Args are the extra host arguments of the role.
	Args []string
	// Env names the additional environment variables of the role.
	Env []string
	// Definition is the frozen role definition.
	Definition []byte
}

// settingsError is one violation. It matches ErrInvalidRoleSettings and its
// kind, and its message names the setting by its path in the configuration.
type settingsError struct {
	kind error
	msg  string
}

func (e *settingsError) Error() string { return e.msg }

func (e *settingsError) Is(target error) bool {
	return target == ErrInvalidRoleSettings || target == e.kind
}

// OwnsArgument reports whether arg is, or contains, an option from owned. The
// list holds every spelling of every option that an adapter owns.
//
//   - A long option, which starts with two hyphens, matches an argument that is
//     equal to it and one that has the form option=value.
//   - A short option, which is one hyphen and one character, matches an
//     argument that is equal to it, and an argument that starts with it without
//     being a long option, which is how a short option appears in a group of
//     combined flags or with an attached value.
//   - An owned name that is neither is matched like a long option.
//
// A value that happens to equal an owned option is rejected too. That is
// deliberate: the adapter cannot tell values from options, and a value that
// looks like an owned option could be read as one by the host.
func OwnsArgument(owned []string, arg string) bool {
	for _, o := range owned {
		switch {
		case o == "":
		case isShortOption(o):
			if arg == o || (strings.HasPrefix(arg, o) && !strings.HasPrefix(arg, "--")) {
				return true
			}
		default:
			if arg == o || strings.HasPrefix(arg, o+"=") {
				return true
			}
		}
	}
	return false
}

// isShortOption reports whether o is one hyphen followed by one character that
// is not a hyphen.
func isShortOption(o string) bool {
	return len(o) >= 2 && o[0] == '-' && o[1] != '-' && utf8.RuneCountInString(o) == 2
}

// optionStart matches the start of a command-line option as option parsers
// read it: one or two hyphens and a letter. A bare "-" or a negative number
// such as "-1" is read as a value, and an option that takes several values
// would absorb it.
var optionStart = regexp.MustCompile(`^--?[A-Za-z]`)

// ValidateRole checks the settings of one role against what the runtime
// described. It reports every violation, joined into one error, and it never
// stops at the first. Each violation matches ErrInvalidRoleSettings and one
// specific sentinel:
//
//   - ErrRuntimeUnavailable: the role names a runtime other than d.Name. An
//     empty name stands for d.Name;
//   - ErrOwnedArgument: an element of args that OwnsArgument reports;
//   - no specific sentinel, only ErrInvalidRoleSettings: an element of args that
//     contains a NUL byte, which no command line can carry, and a first element
//     of args that does not begin with '-'. Args are extra options for the host
//     and the prompt is passed separately, so the list must start with an option
//     and a value can only follow the option that it belongs to;
//   - ErrOwnedEnvironment: an env name that d.OwnedEnv lists;
//   - ErrCapabilityMissing: hostCustomization isolated, subagents readOnly or
//     scopeEnforcement host without the matching capability. Only an explicit
//     setting is refused: the default customization of the Evaluator falls back
//     to inherit (ResolveCustomization);
//   - ErrRoleDefinitionTooLarge: a definition longer than
//     d.MaxRoleDefinitionBytes, when that is not 0.
//
// Per-Turn step and cost caps are not settings of a role, and a host without
// support for them is not an error: the runtime reports in Launch which caps it
// applied. Each message names the role and the setting, and an argument by its
// index.
func ValidateRole(d Description, role domain.Role, s RoleSettings) error {
	var errs []error
	bad := func(kind error, format string, args ...any) {
		errs = append(errs, &settingsError{kind: kind, msg: fmt.Sprintf(format, args...)})
	}
	at := "agents." + string(role)
	if s.Runtime != "" && s.Runtime != d.Name {
		bad(ErrRuntimeUnavailable, "%s.runtime: the runtime %q is not available, this engine has %q", at, s.Runtime, d.Name)
	}
	for i, arg := range s.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			// exec refuses an argument with a NUL byte, so every launch of the role
			// would fail with EINVAL (R-RUN-04).
			bad(ErrInvalidRoleSettings, "%s.args[%d]: the argument contains a NUL byte, which cannot be passed in a command line", at, i)
		}
		if i == 0 && !optionStart.MatchString(arg) {
			// args are extra options for the host, and the prompt is passed
			// separately: a first element that is a value would be read as the
			// value of whatever option precedes args, or as the prompt (R-RUN-09).
			bad(ErrInvalidRoleSettings, "%s.args[0]: %q does not begin with an option ('-' or '--' and a letter): args are extra options for the host and must start with an option", at, arg)
		}
		if OwnsArgument(d.OwnedArgs, arg) {
			bad(ErrOwnedArgument, "%s.args[%d]: %q is an option that the runtime %q sets itself", at, i, arg, d.Name)
		}
	}
	for i, name := range s.Env {
		if slices.Contains(d.OwnedEnv, name) {
			bad(ErrOwnedEnvironment, "%s.env[%d]: %q is a variable that the runtime %q sets itself", at, i, name, d.Name)
		}
	}
	if s.Customization == domain.CustomizationIsolated && !d.Capabilities.Isolation {
		bad(ErrCapabilityMissing, "%s.hostCustomization: %s needs a runtime that can isolate, and %q cannot", at, s.Customization, d.Name)
	}
	if s.Subagents == SubagentsReadOnly && !d.Capabilities.ReadOnlySubagents {
		bad(ErrCapabilityMissing, "%s.subagents: %s needs a runtime with read-only subagents, and %q has none", at, s.Subagents, d.Name)
	}
	if s.ScopeEnforcement == ScopeHost && !d.Capabilities.ScopeRules {
		bad(ErrCapabilityMissing, "%s.scopeEnforcement: %s needs a runtime with path-scoped rules, and %q has none", at, s.ScopeEnforcement, d.Name)
	}
	if d.MaxRoleDefinitionBytes > 0 && len(s.Definition) > d.MaxRoleDefinitionBytes {
		bad(ErrRoleDefinitionTooLarge, "%s: the role definition has %d bytes, the runtime %q accepts at most %d",
			at, len(s.Definition), d.Name, d.MaxRoleDefinitionBytes)
	}
	return errors.Join(errs...)
}

// ResolveCustomization returns the host customization that a role runs with
// and whether isolation was wanted by default but is unavailable. A requested
// scope is returned as it is, without a flag: ValidateRole refuses an isolated
// one that the runtime cannot provide. Without a request the Evaluator gets
// isolated where the runtime has the Isolation capability, and inherit, with
// isolationUnavailable true, where it has not; every other role gets inherit
// (SPEC §14, R-CFG-03).
func ResolveCustomization(d Description, role domain.Role, requested domain.Customization) (applied domain.Customization, isolationUnavailable bool) {
	switch {
	case requested != "":
		return requested, false
	case role != domain.RoleEvaluator:
		return domain.CustomizationInherit, false
	case d.Capabilities.Isolation:
		return domain.CustomizationIsolated, false
	default:
		return domain.CustomizationInherit, true
	}
}

// CheckReceipt compares what the host reported at session start with what the
// runtime applied, and returns one mismatch for each value that the runtime set
// itself and that the receipt contradicts (SPEC §11, Launch receipt):
//
//   - the working directory, compared as a path after filepath.Clean;
//   - the session ID, compared as text;
//   - each removed tool that the receipt still lists, with an empty Expected
//     and the tool name as Reported.
//
// A value is compared only when both sides have it: a receipt without the
// value, and a launch that set none (the host chose the session ID), are not
// contradictions. The permission mode is never compared in M1a, because scope
// enforcement is post-MVP. Values that come from the user's host settings or
// from args, such as the other tools, are not compared either, because the
// adapter does not interpret args.
func CheckReceipt(l Launch, r domain.LaunchReceipt) []domain.ReceiptMismatch {
	var out []domain.ReceiptMismatch
	if l.Workspace != "" && r.WorkingDirectory != "" && filepath.Clean(l.Workspace) != filepath.Clean(r.WorkingDirectory) {
		out = append(out, domain.ReceiptMismatch{
			Field: domain.ReceiptFieldWorkingDirectory, Expected: l.Workspace, Reported: r.WorkingDirectory,
		})
	}
	if l.SessionID != "" && r.SessionID != "" && string(l.SessionID) != r.SessionID {
		out = append(out, domain.ReceiptMismatch{
			Field: domain.ReceiptFieldSessionID, Expected: string(l.SessionID), Reported: r.SessionID,
		})
	}
	var seen []string
	for _, tool := range l.RemovedTools {
		if slices.Contains(seen, tool) {
			continue
		}
		seen = append(seen, tool)
		if slices.Contains(r.Tools, tool) {
			out = append(out, domain.ReceiptMismatch{Field: domain.ReceiptFieldTools, Reported: tool})
		}
	}
	return out
}
