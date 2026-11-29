// Package manifest builds and checks the Run manifest (SPEC §12.4, invariant
// 12). At Run start the engine freezes the effective configuration, the
// contents of the role definitions and the workflow identifier and version by
// copying them into the Run directory; the manifest, manifest.json, refers to
// the copies by path, size and SHA-256 and records the contracts that the
// engine supported when the Run started. A digest is recorded in addition to
// the copy, never instead of it.
//
// The package is pure: it builds the bytes of the files and checks bytes that
// were read back, and it writes nothing. The engine writes the files.
//
// Since M1a the manifest also records what the engine knows about the runtimes
// at Run start: for each runtime the host version that was observed and the
// names of the environment variables that its adapter passes (never their
// values, R-RUN-07), and for each role the runtime it uses and the host
// customization, delegation enforcement and caps that were applied
// (R-MAN-04, R-CFG-03). The engine fills them from the description that the
// runtime gives; this package only validates and records them.
//
// Since M1b a Run with a repository also records the repository (its top
// level, the frozen base commit and ref, the integration ref and the workspace
// root) and, when the plan was written by hand, freezes the plan file as
// definitions/plan.json next to the role definitions and refers to it. The
// package neither reads the repository nor checks the plan: it validates the
// shape of the record and the path of the reference, and the engine verifies
// the frozen plan file when it opens the Run.
//
// On resume, CheckCompatible refuses a Run that was recorded under different
// engine or event contracts. No migration procedure exists yet, so every
// incompatible Run is refused. When a migration is first needed it will be a
// separate, explicitly invoked user procedure that rewrites a Run to the
// current contracts; the engine does not model one. Compare detects that the
// configuration or a role definition now differs from the frozen copy, and
// CompareRuntimes that a host version now differs from the recorded one; they
// never apply a change (R-MAN-01, R-MAN-03, T-14).
package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	json "encoding/json/v2"

	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/version"
)

// SchemaVersion is the schema version of manifest.json. Version 2 added the
// runtimes and agents members (M1a). Version 3 added the repository record and
// the reference to the frozen hand-written plan (M1b).
const SchemaVersion = 3

// ErrInvalidManifest is wrapped by every error about the content of a
// manifest that is not an incompatibility: a decode error, a validation error
// and a failed build.
var ErrInvalidManifest = errors.New("invalid Run manifest")

// ErrIncompatible is matched by an *IncompatibleError: the Run was recorded
// under engine or event contracts that this engine does not support.
var ErrIncompatible = errors.New("the Run was recorded under incompatible contracts")

var (
	digestPattern      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	workflowIDPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	runtimeNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	envNamePattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Bounds of the recorded texts and lists.
const (
	// maxEngineVersionBytes bounds the recorded engine version.
	maxEngineVersionBytes = 128
	// maxRuntimeNameBytes bounds the name of a runtime.
	maxRuntimeNameBytes = 64
	// maxHostVersionBytes bounds the recorded version of a host.
	maxHostVersionBytes = 128
	// maxEnvironmentNames bounds the list of the environment variable names of
	// one runtime, and maxEnvironmentNameBytes each name. They equal the bounds
	// of the Turn record, which lists the names that one launch used.
	maxEnvironmentNames     = 1024
	maxEnvironmentNameBytes = 256
	// maxRepositoryPathBytes bounds the repository root and the workspace root,
	// and maxBaseRefBytes the name of the ref that HEAD pointed to.
	maxRepositoryPathBytes = 4096
	maxBaseRefBytes        = 1024
)

// Versions are the contract versions that decide whether a Run can be
// resumed. The engine version string is not among them: it is informative.
type Versions struct {
	ManifestSchema  int
	WorkflowID      string
	WorkflowVersion int
	WorkflowDigest  string // "sha256:" and the lowercase hex digest of the workflow
	EventSchema     int
	ConfigSchema    int
}

// Current returns the versions that this engine supports: the manifest and
// configuration schema versions, the workflow identifier, version and digest
// of the embedded tables, and the event schema version.
func Current() Versions {
	return Versions{
		ManifestSchema:  SchemaVersion,
		WorkflowID:      fsm.WorkflowID,
		WorkflowVersion: fsm.WorkflowVersion,
		WorkflowDigest:  "sha256:" + fsm.Digest(),
		EventSchema:     domain.EventSchemaVersion,
		ConfigSchema:    config.SchemaVersion,
	}
}

// RoleDefinitionRef refers to the frozen copy of the definition of one role.
type RoleDefinitionRef struct {
	Role       domain.Role        `json:"role"`
	Definition domain.ArtifactRef `json:"definition"`
}

// RuntimeRecord is what the Run records about one runtime at its start.
type RuntimeRecord struct {
	// Name is the name of the runtime, the value that agents.<role>.runtime
	// takes: lower case letters, digits and hyphens, starting with a letter.
	Name string `json:"name"`
	// Version is the host version that was observed at Run start. It is absent
	// when the host did not report one. A later Turn records the version that
	// served it (R-MAN-03).
	Version string `json:"version,omitzero"`
	// Environment lists the names, never the values, of the variables that the
	// adapter passes from Bellona's environment when they are set, and of those
	// that it sets itself (SPEC §11, R-RUN-07). It is sorted, without
	// duplicates, and may be empty.
	Environment []string `json:"environment"`
}

// AgentRecord is what the Run records about the launch settings of one role:
// the runtime that serves it and what the adapter applied (R-MAN-04,
// R-CFG-03).
type AgentRecord struct {
	Role domain.Role `json:"role"`
	// Runtime names an entry of Manifest.Runtimes.
	Runtime string `json:"runtime"`
	// HostCustomization is the scope that will be applied.
	HostCustomization domain.Customization `json:"hostCustomization"`
	// IsolationUnavailable is true only when the default of the role was
	// isolated but the runtime cannot isolate, so that the Run records that
	// isolation was not applied (SPEC §14).
	IsolationUnavailable bool `json:"isolationUnavailable"`
	// DelegationEnforced is true when the adapter removes the tools that start
	// other agents for this role. It is false for a role that may not delegate
	// when the host cannot remove them, and then records that the contract is
	// not enforced (SPEC §11.1).
	DelegationEnforced bool `json:"delegationEnforced"`
	// StepCap is true when the host can apply maxAgentSteps.
	StepCap bool `json:"stepCap"`
	// CostCap is true when the host can apply maxTurnCostUsd.
	CostCap bool `json:"costCap"`
}

// RepositoryRecord is what a Run records about the repository that it works on
// (M1b). Every path is absolute and in clean form, and the workspace root lies
// outside the working tree of the repository.
type RepositoryRecord struct {
	// Root is the top level of the user's working tree.
	Root string `json:"root"`
	// BaseCommit is the commit that the Run froze as its base (SPEC §10.2 step
	// 1).
	BaseCommit domain.CommitID `json:"baseCommit"`
	// BaseRef is the ref that HEAD pointed to when the base was frozen, for
	// example refs/heads/main. It is absent for a detached HEAD.
	BaseRef string `json:"baseRef,omitzero"`
	// Dirty is true when the working tree had uncommitted changes at that time,
	// which is possible only when the configuration did not require a clean
	// repository. It is absent otherwise.
	Dirty bool `json:"dirty,omitzero"`
	// IntegrationRef is the Bellona ref of the Run's line of accepted work:
	// domain.IntegrationRef(RunID).
	IntegrationRef string `json:"integrationRef"`
	// WorkspaceRoot is the directory that holds the worktrees of the Run.
	WorkspaceRoot string `json:"workspaceRoot"`
}

// Manifest is the content of manifest.json. Runtimes and Agents are lists, not
// maps: a list is required and has one deterministic order. Both are empty for
// a Run created by an engine without a runtime. Repository is absent for a Run
// that has no repository, and Plan is absent for a Run whose plan is not given
// by hand; Plan, when present, refers to the frozen plan file at
// domain.PlanInputPath.
type Manifest struct {
	SchemaVersion         int                 `json:"schemaVersion"`
	RunID                 domain.RunID        `json:"runId"`
	EngineVersion         string              `json:"engineVersion"`
	WorkflowID            string              `json:"workflowId"`
	WorkflowVersion       int                 `json:"workflowVersion"`
	WorkflowDigest        string              `json:"workflowDigest"`
	EventSchemaVersion    int                 `json:"eventSchemaVersion"`
	ConfigSchemaVersion   int                 `json:"configSchemaVersion"`
	Policy                domain.ArtifactRef  `json:"policy"`
	RoleDefinitions       []RoleDefinitionRef `json:"roleDefinitions"`
	RoleDefinitionsDigest string              `json:"roleDefinitionsDigest"`
	Runtimes              []RuntimeRecord     `json:"runtimes"`
	Agents                []AgentRecord       `json:"agents"`
	Repository            RepositoryRecord    `json:"repository,omitzero"`
	Plan                  domain.ArtifactRef  `json:"plan,omitzero"`
}

// Versions returns the contract versions that the manifest records.
func (m Manifest) Versions() Versions {
	return Versions{
		ManifestSchema:  m.SchemaVersion,
		WorkflowID:      m.WorkflowID,
		WorkflowVersion: m.WorkflowVersion,
		WorkflowDigest:  m.WorkflowDigest,
		EventSchema:     m.EventSchemaVersion,
		ConfigSchema:    m.ConfigSchemaVersion,
	}
}

// valueError is the Err of every validation error: it matches
// ErrInvalidManifest and strictjson.ErrInvalidValue.
type valueError struct{}

func (valueError) Error() string   { return ErrInvalidManifest.Error() }
func (valueError) Unwrap() []error { return []error{ErrInvalidManifest, strictjson.ErrInvalidValue} }

func invalid(pointer, format string, args ...any) error {
	return &strictjson.Error{Pointer: pointer, Err: valueError{}, Detail: fmt.Sprintf(format, args...)}
}

// Validate checks the formats of the manifest and its internal consistency:
// a valid Run ID, a non-empty engine version, a valid workflow identifier,
// positive versions, digests of the form "sha256:" and 64 lowercase hex
// characters, the policy at domain.PolicyPath, exactly one definition per
// role in the order of domain.Roles at domain.RoleDefinitionPath, a role
// definitions digest that agrees with the references, runtimes sorted by name
// without duplicates with valid names, versions and environment names, and
// agents that are either empty or one entry per role in the order of
// domain.Roles, each naming a listed runtime. When the repository record is set,
// its root and workspace root are absolute and in clean form, the workspace root
// is neither the root nor inside it, the base commit is valid, the base ref is
// absent or starts with refs/ (valid UTF-8 of at most 1024 bytes without control
// characters), and the integration ref is domain.IntegrationRef of the Run. When
// the plan reference is set, it is valid and at domain.PlanInputPath. It never
// compares a version with the version that this engine supports: that is
// CheckCompatible. The first violation is returned as a *strictjson.Error
// that names the member by its JSON Pointer.
func (m Manifest) Validate() error {
	if m.SchemaVersion < 1 {
		return invalid("/schemaVersion", "schema version %d is not positive", m.SchemaVersion)
	}
	if err := m.RunID.Validate(); err != nil {
		return invalid("/runId", "%v", err)
	}
	switch {
	case m.EngineVersion == "":
		return invalid("/engineVersion", "the engine version is empty")
	case len(m.EngineVersion) > maxEngineVersionBytes || !utf8.ValidString(m.EngineVersion) ||
		strings.ContainsFunc(m.EngineVersion, func(r rune) bool { return r < ' ' || r == 0x7f }):
		return invalid("/engineVersion", "the engine version is too long or contains control characters")
	case !workflowIDPattern.MatchString(m.WorkflowID):
		return invalid("/workflowId", "%q does not match %s", m.WorkflowID, workflowIDPattern)
	case m.WorkflowVersion < 1:
		return invalid("/workflowVersion", "workflow version %d is not positive", m.WorkflowVersion)
	case !digestPattern.MatchString(m.WorkflowDigest):
		return invalid("/workflowDigest", "the digest must be %q followed by 64 lowercase hex characters", "sha256:")
	case m.EventSchemaVersion < 1:
		return invalid("/eventSchemaVersion", "event schema version %d is not positive", m.EventSchemaVersion)
	case m.ConfigSchemaVersion < 1:
		return invalid("/configSchemaVersion", "configuration schema version %d is not positive", m.ConfigSchemaVersion)
	}
	if err := m.Policy.Validate(); err != nil {
		return invalid("/policy", "%v", err)
	}
	if m.Policy.Path != domain.PolicyPath {
		return invalid("/policy/path", "the policy is at %q, want %q", m.Policy.Path, domain.PolicyPath)
	}
	roles := domain.Roles()
	if len(m.RoleDefinitions) != len(roles) {
		return invalid("/roleDefinitions", "%d role definitions, want one for each of the %d roles", len(m.RoleDefinitions), len(roles))
	}
	for i, r := range m.RoleDefinitions {
		at := "/roleDefinitions/" + strconv.Itoa(i)
		switch {
		case r.Role != roles[i]:
			return invalid(at+"/role", "role %q at position %d, want %q (one per role, in the order of the roles)", string(r.Role), i, string(roles[i]))
		case r.Definition.Validate() != nil:
			return invalid(at+"/definition", "%v", r.Definition.Validate())
		case r.Definition.Path != domain.RoleDefinitionPath(r.Role):
			return invalid(at+"/definition/path", "the definition of %s is at %q, want %q", r.Role, r.Definition.Path, domain.RoleDefinitionPath(r.Role))
		}
	}
	if !digestPattern.MatchString(m.RoleDefinitionsDigest) {
		return invalid("/roleDefinitionsDigest", "the digest must be %q followed by 64 lowercase hex characters", "sha256:")
	}
	if want := roleDefinitionsDigest(m.RoleDefinitions); m.RoleDefinitionsDigest != want {
		return invalid("/roleDefinitionsDigest", "the digest does not agree with the role definitions, want %s", want)
	}
	if err := validateRuntimes(m.Runtimes); err != nil {
		return err
	}
	if err := validateAgents(m.Agents, m.Runtimes); err != nil {
		return err
	}
	if m.Repository != (RepositoryRecord{}) {
		if err := validateRepository(m.RunID, m.Repository); err != nil {
			return err
		}
	}
	if !m.Plan.IsZero() {
		if err := m.Plan.Validate(); err != nil {
			return invalid("/plan", "%v", err)
		}
		if m.Plan.Path != domain.PlanInputPath {
			return invalid("/plan/path", "the plan is at %q, want %q", m.Plan.Path, domain.PlanInputPath)
		}
	}
	return nil
}

// validateRepository checks the repository record of the Run id.
func validateRepository(id domain.RunID, r RepositoryRecord) error {
	if err := checkAbsolutePath("/repository/root", r.Root); err != nil {
		return err
	}
	if err := r.BaseCommit.Validate(); err != nil {
		return invalid("/repository/baseCommit", "%v", err)
	}
	switch {
	case r.BaseRef == "":
	case len(r.BaseRef) > maxBaseRefBytes || !utf8.ValidString(r.BaseRef) ||
		strings.ContainsFunc(r.BaseRef, func(c rune) bool { return c < ' ' || c == 0x7f }):
		return invalid("/repository/baseRef", "the base ref is too long (more than %d bytes), is not valid UTF-8 or contains control characters", maxBaseRefBytes)
	case !strings.HasPrefix(r.BaseRef, "refs/"):
		return invalid("/repository/baseRef", "%q does not start with refs/", r.BaseRef)
	}
	if want := domain.IntegrationRef(id); r.IntegrationRef != want {
		return invalid("/repository/integrationRef", "the integration ref is %q, want %q", r.IntegrationRef, want)
	}
	if err := checkAbsolutePath("/repository/workspaceRoot", r.WorkspaceRoot); err != nil {
		return err
	}
	if rel, err := filepath.Rel(r.Root, r.WorkspaceRoot); err == nil &&
		(rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return invalid("/repository/workspaceRoot", "the workspace root %q is the repository root or lies inside it", r.WorkspaceRoot)
	}
	return nil
}

// checkAbsolutePath checks a path that the manifest records: valid UTF-8 of at
// most 4096 bytes without a NUL byte, absolute and in clean form.
func checkAbsolutePath(pointer, p string) error {
	switch {
	case p == "":
		return invalid(pointer, "the path is empty")
	case len(p) > maxRepositoryPathBytes || !utf8.ValidString(p) || strings.IndexByte(p, 0) >= 0:
		return invalid(pointer, "the path is too long (more than %d bytes), is not valid UTF-8 or contains a NUL byte", maxRepositoryPathBytes)
	case !filepath.IsAbs(p):
		return invalid(pointer, "%q is not an absolute path", p)
	case filepath.Clean(p) != p:
		return invalid(pointer, "%q is not in clean form", p)
	}
	return nil
}

// validateRuntimes checks the list of runtime records: valid names in strictly
// increasing order, valid versions and valid environment names in strictly
// increasing order.
func validateRuntimes(runtimes []RuntimeRecord) error {
	for i, r := range runtimes {
		at := "/runtimes/" + strconv.Itoa(i)
		switch {
		case len(r.Name) > maxRuntimeNameBytes || !runtimeNamePattern.MatchString(r.Name):
			return invalid(at+"/name", "%q is not a runtime name (%s, at most %d bytes)", r.Name, runtimeNamePattern, maxRuntimeNameBytes)
		case i > 0 && runtimes[i-1].Name == r.Name:
			return invalid(at+"/name", "runtime %q is listed twice", r.Name)
		case i > 0 && runtimes[i-1].Name > r.Name:
			return invalid(at+"/name", "runtime %q is listed after %q; the runtimes are sorted by name", r.Name, runtimes[i-1].Name)
		case len(r.Version) > maxHostVersionBytes || !utf8.ValidString(r.Version) ||
			strings.ContainsFunc(r.Version, func(c rune) bool { return c < ' ' || c == 0x7f }):
			return invalid(at+"/version", "the host version is too long (more than %d bytes), is not valid UTF-8 or contains control characters", maxHostVersionBytes)
		case len(r.Environment) > maxEnvironmentNames:
			return invalid(at+"/environment", "%d names exceed the limit of %d", len(r.Environment), maxEnvironmentNames)
		}
		for j, name := range r.Environment {
			ej := at + "/environment/" + strconv.Itoa(j)
			switch {
			case len(name) > maxEnvironmentNameBytes || !envNamePattern.MatchString(name):
				return invalid(ej, "%q is not an environment variable name (%s, at most %d bytes)", name, envNamePattern, maxEnvironmentNameBytes)
			case j > 0 && r.Environment[j-1] == name:
				return invalid(ej, "environment variable %q is listed twice", name)
			case j > 0 && r.Environment[j-1] > name:
				return invalid(ej, "environment variable %q is listed after %q; the names are sorted", name, r.Environment[j-1])
			}
		}
	}
	return nil
}

// validateAgents checks the list of agent records against the roles and the
// listed runtimes. An empty list is valid: the Run was created without a
// runtime, or before the runtime was described.
func validateAgents(agents []AgentRecord, runtimes []RuntimeRecord) error {
	if len(agents) == 0 {
		return nil
	}
	roles := domain.Roles()
	if len(agents) != len(roles) {
		return invalid("/agents", "%d agent records, want none or one for each of the %d roles", len(agents), len(roles))
	}
	for i, a := range agents {
		at := "/agents/" + strconv.Itoa(i)
		switch {
		case a.Role != roles[i]:
			return invalid(at+"/role", "role %q at position %d, want %q (one per role, in the order of the roles)", string(a.Role), i, string(roles[i]))
		case !slices.ContainsFunc(runtimes, func(r RuntimeRecord) bool { return r.Name == a.Runtime }):
			return invalid(at+"/runtime", "the runtime %q of the %s is not listed in runtimes", a.Runtime, a.Role)
		case !a.HostCustomization.Valid():
			return invalid(at+"/hostCustomization", "%q is not a host customization scope", string(a.HostCustomization))
		}
	}
	return nil
}

// roleDefinitionsDigest returns "sha256:" and the hex SHA-256 of the
// concatenation, in the order given, of "<role> <SHA-256 of the definition,
// lowercase hex>\n".
func roleDefinitionsDigest(refs []RoleDefinitionRef) string {
	h := sha256.New()
	for _, r := range refs {
		fmt.Fprintf(h, "%s %s\n", r.Role, r.Definition.SHA256) //nolint:errcheck // writing to a hash.Hash never returns an error
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// BuildInput is the input of Build.
type BuildInput struct {
	RunID domain.RunID
	// Effective is the effective configuration, the result of
	// config.Resolve.
	Effective config.Config
	// Roles holds the definition of every role, in the order of
	// domain.Roles.
	Roles []domain.RoleDefinition
	// EngineVersion is the engine version to record. Empty means
	// version.Engine.
	EngineVersion string
	// Versions are the contract versions to record. The zero value means
	// Current(). They are recorded as given, so that a test can create a Run
	// whose versions this engine does not support.
	Versions Versions
	// Runtimes are the runtime records, sorted by name. Nil means none.
	Runtimes []RuntimeRecord
	// Agents are the agent records: none, or one per role in the order of
	// domain.Roles. Nil means none.
	Agents []AgentRecord
	// Repository is the repository record of a Run that works on a repository.
	// Nil means none. It is validated as Manifest.Validate does.
	Repository *RepositoryRecord
	// Plan holds the bytes of the hand-written plan to freeze as
	// definitions/plan.json. Nil means there is none; a non-nil plan must not be
	// empty. The package does not interpret the bytes: the engine validates
	// the plan before it passes it.
	Plan []byte
}

// File is a file that the engine writes into the Run directory.
type File struct {
	// Path is relative to the Run directory.
	Path string
	Data []byte
}

// Frozen is the result of Build.
type Frozen struct {
	Manifest Manifest
	// Files holds policy.json, the role definitions, definitions/plan.json when
	// there is a plan and, last, manifest.json, in the order in which the engine
	// writes them: every file that the manifest refers to exists before the
	// manifest does.
	Files []File
}

// Build freezes a Run start. It validates the effective configuration
// (config.Config.ValidateEffective) and the role definitions
// (domain.ValidateRoleDefinitions), and returns the files to write and the
// manifest that refers to them: policy.json holds the effective configuration
// in the indented form of strictjson.EncodeIndent; definitions/roles/<role>.md
// holds a copy of each definition, byte for byte, in the order of
// domain.Roles; definitions/plan.json holds the bytes of the plan as given, when
// there is one, and the manifest refers to it; manifest.json comes last. The
// result is deterministic, and shares no memory with the input: the runtime and
// agent records are copied, and an absent list becomes an empty one.
func Build(in BuildInput) (Frozen, error) {
	if err := in.RunID.Validate(); err != nil {
		return Frozen{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	if err := in.Effective.ValidateEffective(); err != nil {
		return Frozen{}, err
	}
	if err := domain.ValidateRoleDefinitions(in.Roles); err != nil {
		return Frozen{}, err
	}
	engine := in.EngineVersion
	if engine == "" {
		engine = version.Engine
	}
	versions := in.Versions
	if versions == (Versions{}) {
		versions = Current()
	}

	policy, err := strictjson.EncodeIndent(in.Effective)
	if err != nil {
		return Frozen{}, fmt.Errorf("%w: encode the effective configuration: %w", ErrInvalidManifest, err)
	}
	policyRef, err := domain.NewArtifactRef(domain.PolicyPath, policy)
	if err != nil {
		return Frozen{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
	}
	files := []File{{Path: domain.PolicyPath, Data: policy}}
	refs := make([]RoleDefinitionRef, 0, len(in.Roles))
	for _, d := range in.Roles {
		path := domain.RoleDefinitionPath(d.Role)
		data := bytes.Clone(d.Content)
		ref, err := domain.NewArtifactRef(path, data)
		if err != nil {
			return Frozen{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
		}
		refs = append(refs, RoleDefinitionRef{Role: d.Role, Definition: ref})
		files = append(files, File{Path: path, Data: data})
	}
	var planRef domain.ArtifactRef
	if in.Plan != nil {
		if len(in.Plan) == 0 {
			return Frozen{}, fmt.Errorf("%w: the plan is empty", ErrInvalidManifest)
		}
		plan := bytes.Clone(in.Plan)
		if planRef, err = domain.NewArtifactRef(domain.PlanInputPath, plan); err != nil {
			return Frozen{}, fmt.Errorf("%w: %w", ErrInvalidManifest, err)
		}
		files = append(files, File{Path: domain.PlanInputPath, Data: plan})
	}
	var repository RepositoryRecord
	if in.Repository != nil {
		if *in.Repository == (RepositoryRecord{}) {
			return Frozen{}, fmt.Errorf("%w: the repository record is empty", ErrInvalidManifest)
		}
		repository = *in.Repository
	}
	m := Manifest{
		SchemaVersion:         versions.ManifestSchema,
		RunID:                 in.RunID,
		EngineVersion:         engine,
		WorkflowID:            versions.WorkflowID,
		WorkflowVersion:       versions.WorkflowVersion,
		WorkflowDigest:        versions.WorkflowDigest,
		EventSchemaVersion:    versions.EventSchema,
		ConfigSchemaVersion:   versions.ConfigSchema,
		Policy:                policyRef,
		RoleDefinitions:       refs,
		RoleDefinitionsDigest: roleDefinitionsDigest(refs),
		Runtimes:              copyRuntimes(in.Runtimes),
		Agents:                append([]AgentRecord{}, in.Agents...),
		Repository:            repository,
		Plan:                  planRef,
	}
	if err := m.Validate(); err != nil {
		return Frozen{}, err
	}
	data, err := strictjson.EncodeIndent(m)
	if err != nil {
		return Frozen{}, fmt.Errorf("%w: encode the manifest: %w", ErrInvalidManifest, err)
	}
	files = append(files, File{Path: domain.ManifestPath, Data: data})
	return Frozen{Manifest: m, Files: files}, nil
}

// copyRuntimes returns a copy of the runtime records that shares no memory
// with them. An absent list and an absent environment become empty ones, so
// that they are encoded as [] and decode to the same value.
func copyRuntimes(in []RuntimeRecord) []RuntimeRecord {
	out := make([]RuntimeRecord, len(in))
	for i, r := range in {
		out[i] = r
		out[i].Environment = append([]string{}, r.Environment...)
	}
	return out
}

// Decode strictly decodes and validates manifest.json. It first reads the
// schema version leniently, and returns an *IncompatibleError for a manifest
// of another schema version, because such a manifest may have other members
// that strict decoding would reject as unknown. Any other error wraps
// ErrInvalidManifest.
func Decode(data []byte) (Manifest, error) {
	// A lenient peek. When it fails or finds no schema version, strict
	// decoding below reports the precise error.
	var peek struct {
		SchemaVersion *int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &peek); err == nil && peek.SchemaVersion != nil && *peek.SchemaVersion != SchemaVersion {
		return Manifest{}, &IncompatibleError{Mismatches: []Mismatch{{
			Field:     "schemaVersion",
			Recorded:  strconv.Itoa(*peek.SchemaVersion),
			Supported: strconv.Itoa(SchemaVersion),
		}}}
	}
	m, err := strictjson.Decode[Manifest](data)
	if err != nil {
		if !errors.Is(err, ErrInvalidManifest) {
			err = fmt.Errorf("%w: %w", ErrInvalidManifest, err)
		}
		return Manifest{}, err
	}
	return m, nil
}

// Mismatch is one contract version that differs from the supported one.
// Field is the name of the manifest member.
type Mismatch struct {
	Field     string
	Recorded  string
	Supported string
}

// IncompatibleError reports that a Run was recorded under contracts that this
// engine does not support, and lists every difference. It matches
// ErrIncompatible under errors.Is.
type IncompatibleError struct {
	Mismatches []Mismatch
}

// Error lists every mismatch and states that resumption is refused.
func (e *IncompatibleError) Error() string {
	parts := make([]string, len(e.Mismatches))
	for i, m := range e.Mismatches {
		parts[i] = fmt.Sprintf("%s was recorded as %s, this engine supports %s", m.Field, m.Recorded, m.Supported)
	}
	return fmt.Sprintf("%s: %s; resumption is refused because no migration procedure exists yet",
		ErrIncompatible, strings.Join(parts, "; "))
}

// Is reports whether target is ErrIncompatible.
func (e *IncompatibleError) Is(target error) bool { return target == ErrIncompatible }

// CheckCompatible returns nil only when every contract version that the
// manifest records equals the supported one: the manifest schema version, the
// workflow identifier, version and digest, the event schema version and the
// configuration schema version. Otherwise it returns an *IncompatibleError
// that lists every mismatch. The engine version string is recorded but not
// compared.
func CheckCompatible(m Manifest, supported Versions) error {
	rec := m.Versions()
	var mismatches []Mismatch
	check := func(field, recorded, want string) {
		if recorded != want {
			mismatches = append(mismatches, Mismatch{Field: field, Recorded: recorded, Supported: want})
		}
	}
	check("schemaVersion", strconv.Itoa(rec.ManifestSchema), strconv.Itoa(supported.ManifestSchema))
	check("workflowId", rec.WorkflowID, supported.WorkflowID)
	check("workflowVersion", strconv.Itoa(rec.WorkflowVersion), strconv.Itoa(supported.WorkflowVersion))
	check("workflowDigest", rec.WorkflowDigest, supported.WorkflowDigest)
	check("eventSchemaVersion", strconv.Itoa(rec.EventSchema), strconv.Itoa(supported.EventSchema))
	check("configSchemaVersion", strconv.Itoa(rec.ConfigSchema), strconv.Itoa(supported.ConfigSchema))
	if len(mismatches) == 0 {
		return nil
	}
	return &IncompatibleError{Mismatches: mismatches}
}

// Changes reports what differs between a frozen Run and the current
// configuration and role definitions.
type Changes struct {
	// Config is true when the current effective configuration differs from
	// the frozen policy.json.
	Config bool
	// Roles lists, in the order of domain.Roles, every role whose current
	// definition differs from the frozen copy.
	Roles []domain.Role
}

// Any reports whether anything changed.
func (c Changes) Any() bool { return c.Config || len(c.Roles) > 0 }

// Compare detects changes of the configuration and of the role definitions
// since the Run was frozen (T-14). Config is true when the SHA-256 of
// strictjson.EncodeIndent(current) differs from the policy reference of the
// manifest; Roles lists every role whose current content hash differs from
// the frozen reference. A nil roles skips the role comparison; otherwise
// roles must pass domain.ValidateRoleDefinitions. A change is reported, never
// applied: the frozen copies keep governing the Run.
func Compare(m Manifest, current config.Config, roles []domain.RoleDefinition) (Changes, error) {
	changed, err := CompareConfig(m, current)
	if err != nil {
		return Changes{}, err
	}
	out := Changes{Config: changed}
	if roles != nil {
		if out.Roles, err = CompareRoles(m, roles); err != nil {
			return Changes{}, err
		}
	}
	return out, nil
}

// CompareConfig reports whether the SHA-256 of strictjson.EncodeIndent of the
// current effective configuration differs from the frozen policy reference of
// the manifest.
func CompareConfig(m Manifest, current config.Config) (bool, error) {
	if err := m.Validate(); err != nil {
		return false, err
	}
	data, err := strictjson.EncodeIndent(current)
	if err != nil {
		return false, fmt.Errorf("%w: encode the current configuration: %w", ErrInvalidManifest, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) != m.Policy.SHA256, nil
}

// CompareRoles returns, in the order of domain.Roles, every role whose
// current definition has a content hash that differs from the frozen
// reference of the manifest. roles must pass domain.ValidateRoleDefinitions.
func CompareRoles(m Manifest, roles []domain.RoleDefinition) ([]domain.Role, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if err := domain.ValidateRoleDefinitions(roles); err != nil {
		return nil, err
	}
	var changed []domain.Role
	for i, d := range roles {
		sum := sha256.Sum256(d.Content)
		if hex.EncodeToString(sum[:]) != m.RoleDefinitions[i].Definition.SHA256 {
			changed = append(changed, d.Role)
		}
	}
	return changed, nil
}

// RuntimeChange reports that the host version of a runtime now differs from
// the version that the manifest recorded.
type RuntimeChange struct {
	// Runtime is the name of the runtime.
	Runtime string
	// Recorded is the version that the manifest records. It is empty when the
	// manifest records no version for the runtime or does not list it.
	Recorded string
	// Current is the version that the caller observed now.
	Current string
}

// CompareRuntimes detects host updates since the Run was frozen (R-MAN-03,
// T-14). current maps runtime names to the host versions that the caller
// observed now. It returns, sorted by runtime name, one RuntimeChange for
// every runtime of current that the manifest does not list or whose recorded
// version differs; nil when there is none. A runtime that the manifest lists
// and current omits is not reported: the caller did not observe it. The
// function is pure: it never runs a host, and a change is reported, never
// applied. The Turns of the Run record the version that served each of them.
func CompareRuntimes(m Manifest, current map[string]string) []RuntimeChange {
	var changes []RuntimeChange
	for _, name := range slices.Sorted(maps.Keys(current)) {
		i := slices.IndexFunc(m.Runtimes, func(r RuntimeRecord) bool { return r.Name == name })
		recorded := ""
		if i >= 0 {
			recorded = m.Runtimes[i].Version
		}
		if i < 0 || recorded != current[name] {
			changes = append(changes, RuntimeChange{Runtime: name, Recorded: recorded, Current: current[name]})
		}
	}
	return changes
}
