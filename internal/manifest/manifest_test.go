package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/version"
)

const testRunID = domain.RunID("run-0123456789abcdef")

func effective(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.Resolve(config.Inputs{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return cfg
}

// roleDefs returns definitions that are independent of the embedded
// placeholders.
func roleDefs() []domain.RoleDefinition {
	var defs []domain.RoleDefinition
	for _, r := range domain.Roles() {
		defs = append(defs, domain.RoleDefinition{Role: r, Content: []byte("# " + string(r) + "\nDefinition text of the " + string(r) + ".\n")})
	}
	return defs
}

func input(t *testing.T) BuildInput {
	t.Helper()
	return BuildInput{RunID: testRunID, Effective: effective(t), Roles: roleDefs()}
}

func build(t *testing.T, in BuildInput) Frozen {
	t.Helper()
	f, err := Build(in)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return f
}

func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func fileMap(f Frozen) map[string][]byte {
	m := make(map[string][]byte)
	for _, file := range f.Files {
		m[file.Path] = file.Data
	}
	return m
}

func TestBuildIsDeterministic(t *testing.T) {
	in := input(t)
	a, b := build(t, in), build(t, in)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("two builds of the same input differ")
	}
	// A freshly resolved configuration and fresh definitions give the same bytes.
	c := build(t, input(t))
	for i := range a.Files {
		if a.Files[i].Path != c.Files[i].Path || !bytes.Equal(a.Files[i].Data, c.Files[i].Data) {
			t.Errorf("file %s differs between independent builds", a.Files[i].Path)
		}
	}
}

func TestBuildFilesAndOrder(t *testing.T) {
	in := input(t)
	f := build(t, in)
	wantPaths := []string{
		"policy.json",
		"definitions/roles/coordinator.md", "definitions/roles/planner.md",
		"definitions/roles/implementer.md", "definitions/roles/evaluator.md",
		"manifest.json",
	}
	var gotPaths []string
	for _, file := range f.Files {
		gotPaths = append(gotPaths, file.Path)
	}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("file paths = %v, want %v", gotPaths, wantPaths)
	}
	files := fileMap(f)
	for _, d := range in.Roles {
		if got := files[domain.RoleDefinitionPath(d.Role)]; !bytes.Equal(got, d.Content) {
			t.Errorf("the file of %s is not a verbatim copy of the definition:\n%q", d.Role, got)
		}
	}
	// policy.json is the effective configuration: it decodes with
	// config.Decode and re-encodes to the frozen bytes.
	policy := files["policy.json"]
	decoded, err := config.Decode(policy)
	if err != nil {
		t.Fatalf("config.Decode(policy.json): %v", err)
	}
	again, err := strictjson.EncodeIndent(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, policy) {
		t.Errorf("policy.json does not survive a decode and encode:\n%s\n%s", policy, again)
	}
	direct, err := strictjson.EncodeIndent(in.Effective)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(direct, policy) {
		t.Errorf("policy.json is not the encoding of the effective configuration:\n%s", policy)
	}
	if !bytes.HasSuffix(policy, []byte("}\n")) || !bytes.Contains(policy, []byte("\n  \"")) {
		t.Errorf("policy.json is not indented with a trailing newline:\n%s", policy)
	}
	// manifest.json is the encoding of the manifest, and decodes to it.
	data := f.Files[len(f.Files)-1].Data
	want, err := strictjson.EncodeIndent(f.Manifest)
	if err != nil || !bytes.Equal(want, data) {
		t.Errorf("manifest.json is not the encoding of the manifest (%v)", err)
	}
	m, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode(manifest.json): %v", err)
	}
	if !reflect.DeepEqual(m, f.Manifest) {
		t.Errorf("the decoded manifest differs:\n%+v\n%+v", m, f.Manifest)
	}
}

func TestBuildRecordsTheContracts(t *testing.T) {
	in := input(t)
	f := build(t, in)
	m := f.Manifest
	files := fileMap(f)

	if m.SchemaVersion != SchemaVersion || m.RunID != testRunID || m.EngineVersion != version.Engine {
		t.Errorf("manifest header = %+v", m)
	}
	if SchemaVersion != 3 {
		t.Errorf("SchemaVersion = %d, want 3 (M1b added the repository and the plan)", SchemaVersion)
	}
	// Without runtime records the two lists are empty, never absent.
	if m.Runtimes == nil || len(m.Runtimes) != 0 || m.Agents == nil || len(m.Agents) != 0 {
		t.Errorf("runtimes = %#v, agents = %#v; want empty lists", m.Runtimes, m.Agents)
	}
	if m.WorkflowID != fsm.WorkflowID || m.WorkflowVersion != fsm.WorkflowVersion || m.WorkflowDigest != "sha256:"+fsm.Digest() {
		t.Errorf("workflow = %q %d %q", m.WorkflowID, m.WorkflowVersion, m.WorkflowDigest)
	}
	if m.EventSchemaVersion != domain.EventSchemaVersion || m.ConfigSchemaVersion != config.SchemaVersion {
		t.Errorf("schema versions = %d, %d", m.EventSchemaVersion, m.ConfigSchemaVersion)
	}
	if got := m.Versions(); got != Current() {
		t.Errorf("Versions() = %+v, want Current() = %+v", got, Current())
	}

	policyRef, err := domain.NewArtifactRef("policy.json", files["policy.json"])
	if err != nil || m.Policy != policyRef {
		t.Errorf("policy reference = %+v, want %+v (%v)", m.Policy, policyRef, err)
	}
	if len(m.RoleDefinitions) != 4 {
		t.Fatalf("%d role definition references", len(m.RoleDefinitions))
	}
	var digestInput strings.Builder
	for i, r := range domain.Roles() {
		ref := m.RoleDefinitions[i]
		want, err := domain.NewArtifactRef(domain.RoleDefinitionPath(r), in.Roles[i].Content)
		if err != nil || ref.Role != r || ref.Definition != want {
			t.Errorf("reference %d = %+v, want %s %+v (%v)", i, ref, r, want, err)
		}
		fmt.Fprintf(&digestInput, "%s %s\n", r, sum(in.Roles[i].Content))
	}
	if want := "sha256:" + sum([]byte(digestInput.String())); m.RoleDefinitionsDigest != want {
		t.Errorf("roleDefinitionsDigest = %s, want %s", m.RoleDefinitionsDigest, want)
	}
	if err := m.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
	if err := CheckCompatible(m, Current()); err != nil {
		t.Errorf("CheckCompatible of a fresh manifest: %v", err)
	}
}

func TestBuildCopiesItsInputs(t *testing.T) {
	// Changing the input afterwards does not change the result.
	in := input(t)
	f := build(t, in)
	want := build(t, input(t))
	for i := range in.Roles {
		for j := range in.Roles[i].Content {
			in.Roles[i].Content[j] = 'X'
		}
	}
	if !reflect.DeepEqual(f, want) {
		t.Error("the result changed with the input")
	}

	// Changing the result does not change the input.
	in = input(t)
	f = build(t, in)
	for _, file := range f.Files {
		for j := range file.Data {
			file.Data[j] = 'X'
		}
	}
	if !reflect.DeepEqual(in.Roles, roleDefs()) {
		t.Error("the role definitions of the input changed with the result")
	}
	// A later build does not see the change either.
	if again := build(t, in); !reflect.DeepEqual(again, want) {
		t.Error("a later build is affected by changes to an earlier result")
	}
}

func TestChangingOneRoleChangesOnlyItsReferenceAndTheDigest(t *testing.T) {
	in := input(t)
	base := build(t, in)
	in.Roles[1].Content = append(in.Roles[1].Content, []byte("An added line.\n")...)
	changed := build(t, in)

	if changed.Manifest.Policy != base.Manifest.Policy {
		t.Error("the policy reference changed")
	}
	if changed.Manifest.RoleDefinitionsDigest == base.Manifest.RoleDefinitionsDigest {
		t.Error("the role definitions digest did not change")
	}
	for i := range base.Manifest.RoleDefinitions {
		same := changed.Manifest.RoleDefinitions[i] == base.Manifest.RoleDefinitions[i]
		if i == 1 && same {
			t.Error("the reference of the planner did not change")
		}
		if i != 1 && !same {
			t.Errorf("the reference of %s changed", domain.Roles()[i])
		}
	}
	if !bytes.Equal(changed.Files[0].Data, base.Files[0].Data) {
		t.Error("policy.json changed")
	}
	for i := 1; i <= 4; i++ {
		same := bytes.Equal(changed.Files[i].Data, base.Files[i].Data)
		if wantSame := i != 2; same != wantSame { // index 2 is the planner
			t.Errorf("file %s: unchanged = %v, want %v", changed.Files[i].Path, same, wantSame)
		}
	}
}

func TestChangingTheConfigurationChangesOnlyThePolicyReference(t *testing.T) {
	in := input(t)
	base := build(t, in)
	in.Effective.Execution.MaxReplans = new(int)
	changed := build(t, in)
	if changed.Manifest.Policy == base.Manifest.Policy {
		t.Error("the policy reference did not change")
	}
	if !reflect.DeepEqual(changed.Manifest.RoleDefinitions, base.Manifest.RoleDefinitions) ||
		changed.Manifest.RoleDefinitionsDigest != base.Manifest.RoleDefinitionsDigest {
		t.Error("the role definitions changed")
	}
}

func TestBuildRecordsGivenVersionsVerbatim(t *testing.T) {
	in := input(t)
	in.EngineVersion = "9.9.9-test"
	v := Current()
	v.EventSchema = domain.EventSchemaVersion + 1
	v.WorkflowVersion = 7
	v.WorkflowDigest = "sha256:" + strings.Repeat("ab", 32)
	v.ConfigSchema = 5
	v.WorkflowID = "other-flow"
	in.Versions = v
	f := build(t, in)
	if f.Manifest.EngineVersion != "9.9.9-test" || f.Manifest.Versions() != v {
		t.Errorf("manifest = %+v", f.Manifest)
	}
	// It is a valid manifest that decodes, and this engine refuses to resume it.
	m, err := Decode(f.Files[len(f.Files)-1].Data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	err = CheckCompatible(m, Current())
	var ie *IncompatibleError
	if !errors.Is(err, ErrIncompatible) || !errors.As(err, &ie) {
		t.Fatalf("CheckCompatible = %v", err)
	}
	var fields []string
	for _, mm := range ie.Mismatches {
		fields = append(fields, mm.Field)
	}
	want := []string{"workflowId", "workflowVersion", "workflowDigest", "eventSchemaVersion", "configSchemaVersion"}
	if !slices.Equal(fields, want) {
		t.Errorf("mismatched fields = %v, want %v", fields, want)
	}
	// The same manifest is compatible with an engine that supports exactly these versions.
	if err := CheckCompatible(m, v); err != nil {
		t.Errorf("CheckCompatible with the recorded versions: %v", err)
	}
}

func TestBuildRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*BuildInput)
		want   error
	}{
		{"empty Run ID", func(in *BuildInput) { in.RunID = "" }, domain.ErrInvalidID},
		{"malformed Run ID", func(in *BuildInput) { in.RunID = "run-xyz" }, domain.ErrInvalidID},
		{"zero configuration", func(in *BuildInput) { in.Effective = config.Config{} }, config.ErrInvalidConfig},
		{"layer, not effective", func(in *BuildInput) { in.Effective = config.Config{SchemaVersion: config.SchemaVersion} }, config.ErrInvalidConfig},
		{"undefined command", func(in *BuildInput) { in.Effective.Verification.RequiredChecks = []string{"missing"} }, config.ErrInvalidConfig},
		{"no definitions", func(in *BuildInput) { in.Roles = nil }, domain.ErrInvalidRoleDefinition},
		{"three definitions", func(in *BuildInput) { in.Roles = in.Roles[:3] }, domain.ErrInvalidRoleDefinition},
		{"wrong order", func(in *BuildInput) { in.Roles[0], in.Roles[1] = in.Roles[1], in.Roles[0] }, domain.ErrInvalidRoleDefinition},
		{"empty definition", func(in *BuildInput) { in.Roles[2].Content = nil }, domain.ErrInvalidRoleDefinition},
		{"invalid UTF-8", func(in *BuildInput) { in.Roles[3].Content = []byte("\xff") }, domain.ErrInvalidRoleDefinition},
		{"oversize definition", func(in *BuildInput) {
			in.Roles[0].Content = bytes.Repeat([]byte("a"), domain.MaxRoleDefinitionBytes+1)
		}, domain.ErrInvalidRoleDefinition},
		{"malformed workflow digest", func(in *BuildInput) {
			in.Versions = Current()
			in.Versions.WorkflowDigest = "not-a-digest"
		}, ErrInvalidManifest},
		{"zero event schema", func(in *BuildInput) {
			in.Versions = Current()
			in.Versions.EventSchema = 0
		}, ErrInvalidManifest},
		{"control character in the engine version", func(in *BuildInput) { in.EngineVersion = "1.0\n" }, ErrInvalidManifest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := input(t)
			tt.mutate(&in)
			got, err := Build(in)
			if !errors.Is(err, tt.want) {
				t.Fatalf("Build error = %v, want %v", err, tt.want)
			}
			if got.Files != nil || got.Manifest.RunID != "" {
				t.Errorf("Build returned %+v with an error", got)
			}
		})
	}
}

func manifestBytes(t *testing.T) []byte {
	t.Helper()
	f := build(t, input(t))
	return f.Files[len(f.Files)-1].Data
}

// edit decodes manifest.json into generic values, applies fn and encodes it
// again.
func edit(t *testing.T, data []byte, fn func(map[string]any)) []byte {
	t.Helper()
	m, err := strictjson.Decode[map[string]any](data)
	if err != nil {
		t.Fatal(err)
	}
	fn(m)
	out, err := strictjson.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// nullMark stands for a JSON null in a document built with edit, which
// cannot hold one; withNull replaces it.
const nullMark = "NULL-PLACEHOLDER"

func withNull(data []byte) []byte {
	return bytes.Replace(data, []byte(`"`+nullMark+`"`), []byte("null"), 1)
}

func TestDecodeRoundTripAndStrictRejections(t *testing.T) {
	valid := manifestBytes(t)
	if _, err := Decode(valid); err != nil {
		t.Fatalf("Decode of a valid manifest: %v", err)
	}
	members := []string{
		"schemaVersion", "runId", "engineVersion", "workflowId", "workflowVersion", "workflowDigest",
		"eventSchemaVersion", "configSchemaVersion", "policy", "roleDefinitions", "roleDefinitionsDigest",
		"runtimes", "agents",
	}
	type tc struct {
		name    string
		data    []byte
		want    error
		pointer string
	}
	var tests []tc
	for _, member := range members {
		tests = append(tests,
			tc{"missing " + member, edit(t, valid, func(m map[string]any) { delete(m, member) }), strictjson.ErrMissingMember, "/" + member},
			tc{"null " + member, withNull(edit(t, valid, func(m map[string]any) { m[member] = nullMark })), strictjson.ErrNull, "/" + member},
		)
		if member != "schemaVersion" { // a different schema version is reported as an incompatibility
			tests = append(tests, tc{"wrong type of " + member, edit(t, valid, func(m map[string]any) { m[member] = true }), strictjson.ErrInvalidValue, "/" + member})
		}
	}
	tests = append(tests,
		tc{"empty input", nil, strictjson.ErrInvalidJSON, ""},
		tc{"not an object", []byte(`[]`), strictjson.ErrInvalidValue, ""},
		tc{"trailing value", append(slices.Clone(valid), valid...), strictjson.ErrTrailingData, ""},
		tc{"trailing garbage", append(slices.Clone(valid), 'x'), strictjson.ErrTrailingData, ""},
		tc{"another schema version with a trailing value", append(edit(t, valid, func(m map[string]any) { m["schemaVersion"] = SchemaVersion + 1 }), '{', '}'), strictjson.ErrTrailingData, ""},
		tc{"unknown member", edit(t, valid, func(m map[string]any) { m["extra"] = 1 }), strictjson.ErrUnknownMember, "/extra"},
		tc{"unknown nested member", edit(t, valid, func(m map[string]any) { m["policy"].(map[string]any)["extra"] = 1 }), strictjson.ErrUnknownMember, "/policy/extra"},
		tc{"unknown reference member", edit(t, valid, func(m map[string]any) {
			m["roleDefinitions"].([]any)[0].(map[string]any)["extra"] = 1
		}), strictjson.ErrUnknownMember, "/roleDefinitions/0/extra"},
		tc{"missing nested member", edit(t, valid, func(m map[string]any) { delete(m["policy"].(map[string]any), "sha256") }), strictjson.ErrMissingMember, "/policy/sha256"},
		tc{"duplicate member", []byte(strings.Replace(string(valid), `"runId":`, `"runId":"x","runId":`, 1)), strictjson.ErrDuplicateMember, "/runId"},
		tc{"unknown role", edit(t, valid, func(m map[string]any) {
			m["roleDefinitions"].([]any)[0].(map[string]any)["role"] = "reviewer"
		}), strictjson.ErrInvalidValue, "/roleDefinitions/0/role"},
		tc{"schemaVersion as a string", edit(t, valid, func(m map[string]any) { m["schemaVersion"] = "1" }), strictjson.ErrInvalidValue, "/schemaVersion"},
		tc{"fractional schemaVersion", edit(t, valid, func(m map[string]any) { m["schemaVersion"] = 1.5 }), strictjson.ErrInvalidValue, "/schemaVersion"},
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decode(tt.data)
			if !errors.Is(err, tt.want) {
				t.Fatalf("Decode error = %v, want %v", err, tt.want)
			}
			if !errors.Is(err, ErrInvalidManifest) {
				t.Errorf("error %v does not match ErrInvalidManifest", err)
			}
			if errors.Is(err, ErrIncompatible) {
				t.Errorf("error %v matches ErrIncompatible", err)
			}
			var se *strictjson.Error
			if !errors.As(err, &se) || se.Pointer != tt.pointer {
				t.Errorf("error %v: pointer = %q, want %q", err, pointerOf(err), tt.pointer)
			}
			if !reflect.DeepEqual(got, Manifest{}) {
				t.Errorf("Decode returned a non-zero value with an error: %+v", got)
			}
		})
	}
}

func pointerOf(err error) string {
	var se *strictjson.Error
	if errors.As(err, &se) {
		return se.Pointer
	}
	return "(none)"
}

func TestDecodeReportsAnotherSchemaVersionAsIncompatible(t *testing.T) {
	valid := manifestBytes(t)
	for name, data := range map[string][]byte{
		"the next version":         edit(t, valid, func(m map[string]any) { m["schemaVersion"] = SchemaVersion + 1 }),
		"the version before":       edit(t, valid, func(m map[string]any) { m["schemaVersion"] = SchemaVersion - 1 }),
		"version 2, of M1a":        edit(t, valid, func(m map[string]any) { m["schemaVersion"] = 2 }),
		"version 0":                edit(t, valid, func(m map[string]any) { m["schemaVersion"] = 0 }),
		"negative version":         edit(t, valid, func(m map[string]any) { m["schemaVersion"] = -4 }),
		"members of another shape": []byte(fmt.Sprintf(`{"schemaVersion":%d,"runId":"run-0123456789abcdef","somethingNew":{"x":[1,2]}}`, SchemaVersion+1)),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Decode(data)
			var ie *IncompatibleError
			if !errors.Is(err, ErrIncompatible) || !errors.As(err, &ie) {
				t.Fatalf("Decode error = %v, want an incompatibility", err)
			}
			if errors.Is(err, ErrInvalidManifest) {
				t.Errorf("an incompatibility must not match ErrInvalidManifest: %v", err)
			}
			if len(ie.Mismatches) != 1 || ie.Mismatches[0].Field != "schemaVersion" || ie.Mismatches[0].Supported != strconv.Itoa(SchemaVersion) {
				t.Errorf("mismatches = %+v", ie.Mismatches)
			}
			if !reflect.DeepEqual(got, Manifest{}) {
				t.Errorf("Decode returned a non-zero value: %+v", got)
			}
		})
	}
	// A Run built with another manifest schema version is incompatible, too.
	in := input(t)
	in.Versions = Current()
	in.Versions.ManifestSchema = SchemaVersion + 1
	f := build(t, in)
	_, err := Decode(f.Files[len(f.Files)-1].Data)
	var ie *IncompatibleError
	if !errors.As(err, &ie) || ie.Mismatches[0].Recorded != strconv.Itoa(SchemaVersion+1) {
		t.Errorf("Decode of the next schema version = %v", err)
	}
	if err := CheckCompatible(f.Manifest, Current()); !errors.Is(err, ErrIncompatible) {
		t.Errorf("CheckCompatible of the next schema version = %v", err)
	}
}

// clone returns a copy of m that shares no list with it, the environment
// lists of the runtime records included.
func clone(m Manifest) Manifest {
	m.RoleDefinitions = slices.Clone(m.RoleDefinitions)
	m.Runtimes = copyRuntimes(m.Runtimes)
	m.Agents = slices.Clone(m.Agents)
	return m
}

func TestValidateRejects(t *testing.T) {
	base := build(t, input(t)).Manifest
	other := strings.Repeat("0", 64)
	tests := []struct {
		name    string
		mutate  func(*Manifest)
		pointer string
	}{
		{"schemaVersion 0", func(m *Manifest) { m.SchemaVersion = 0 }, "/schemaVersion"},
		{"negative schemaVersion", func(m *Manifest) { m.SchemaVersion = -1 }, "/schemaVersion"},
		{"empty Run ID", func(m *Manifest) { m.RunID = "" }, "/runId"},
		{"malformed Run ID", func(m *Manifest) { m.RunID = "run-1" }, "/runId"},
		{"empty engine version", func(m *Manifest) { m.EngineVersion = "" }, "/engineVersion"},
		{"engine version with a newline", func(m *Manifest) { m.EngineVersion = "1\n2" }, "/engineVersion"},
		{"engine version too long", func(m *Manifest) { m.EngineVersion = strings.Repeat("v", 129) }, "/engineVersion"},
		{"empty workflow ID", func(m *Manifest) { m.WorkflowID = "" }, "/workflowId"},
		{"workflow ID with a space", func(m *Manifest) { m.WorkflowID = "a b" }, "/workflowId"},
		{"workflow version 0", func(m *Manifest) { m.WorkflowVersion = 0 }, "/workflowVersion"},
		{"workflow digest without prefix", func(m *Manifest) { m.WorkflowDigest = other }, "/workflowDigest"},
		{"workflow digest wrong prefix", func(m *Manifest) { m.WorkflowDigest = "sha1:" + other }, "/workflowDigest"},
		{"workflow digest upper case", func(m *Manifest) { m.WorkflowDigest = "sha256:" + strings.ToUpper(strings.Repeat("ab", 32)) }, "/workflowDigest"},
		{"workflow digest short", func(m *Manifest) { m.WorkflowDigest = "sha256:abcd" }, "/workflowDigest"},
		{"workflow digest long", func(m *Manifest) { m.WorkflowDigest = "sha256:" + other + "0" }, "/workflowDigest"},
		{"event schema 0", func(m *Manifest) { m.EventSchemaVersion = 0 }, "/eventSchemaVersion"},
		{"configuration schema 0", func(m *Manifest) { m.ConfigSchemaVersion = 0 }, "/configSchemaVersion"},
		{"policy path", func(m *Manifest) { m.Policy.Path = "policy2.json" }, "/policy/path"},
		{"policy path in a directory", func(m *Manifest) { m.Policy.Path = "definitions/policy.json" }, "/policy/path"},
		{"policy digest", func(m *Manifest) { m.Policy.SHA256 = "XYZ" }, "/policy"},
		{"policy size", func(m *Manifest) { m.Policy.Size = -1 }, "/policy"},
		{"no role definitions", func(m *Manifest) { m.RoleDefinitions = nil }, "/roleDefinitions"},
		{"three role definitions", func(m *Manifest) { m.RoleDefinitions = m.RoleDefinitions[:3] }, "/roleDefinitions"},
		{"five role definitions", func(m *Manifest) { m.RoleDefinitions = append(m.RoleDefinitions, m.RoleDefinitions[0]) }, "/roleDefinitions"},
		{"role definitions in the wrong order", func(m *Manifest) {
			m.RoleDefinitions[0], m.RoleDefinitions[1] = m.RoleDefinitions[1], m.RoleDefinitions[0]
		}, "/roleDefinitions/0/role"},
		{"duplicate role", func(m *Manifest) { m.RoleDefinitions[3].Role = domain.RoleCoordinator }, "/roleDefinitions/3/role"},
		{"definition path of another role", func(m *Manifest) {
			m.RoleDefinitions[1].Definition.Path = domain.RoleDefinitionPath(domain.RoleEvaluator)
		}, "/roleDefinitions/1/definition/path"},
		{"definition path outside definitions", func(m *Manifest) { m.RoleDefinitions[2].Definition.Path = "implementer.md" }, "/roleDefinitions/2/definition/path"},
		{"definition path invalid", func(m *Manifest) { m.RoleDefinitions[2].Definition.Path = "../implementer.md" }, "/roleDefinitions/2/definition"},
		{"definition digest malformed", func(m *Manifest) { m.RoleDefinitions[0].Definition.SHA256 = "abc" }, "/roleDefinitions/0/definition"},
		{"role definitions digest without prefix", func(m *Manifest) { m.RoleDefinitionsDigest = other }, "/roleDefinitionsDigest"},
		{"role definitions digest malformed", func(m *Manifest) { m.RoleDefinitionsDigest = "sha256:xyz" }, "/roleDefinitionsDigest"},
		{"role definitions digest inconsistent", func(m *Manifest) { m.RoleDefinitionsDigest = "sha256:" + other }, "/roleDefinitionsDigest"},
		{"a reference changed without the digest", func(m *Manifest) { m.RoleDefinitions[2].Definition.SHA256 = other }, "/roleDefinitionsDigest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := clone(base)
			tt.mutate(&m)
			err := m.Validate()
			if !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, strictjson.ErrInvalidValue) {
				t.Fatalf("Validate = %v, want an invalid manifest error", err)
			}
			if got := pointerOf(err); got != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", got, tt.pointer, err)
			}
			// The same defect is reported by Decode of the encoded form.
			if data, encErr := strictjson.Encode(m); encErr == nil && tt.name != "no role definitions" {
				// A schema version other than the supported one is an
				// incompatibility, not a malformed manifest.
				if _, err := Decode(data); !errors.Is(err, ErrInvalidManifest) && !(tt.pointer == "/schemaVersion" && errors.Is(err, ErrIncompatible)) {
					t.Errorf("Decode of the invalid manifest = %v", err)
				}
			}
		})
	}
	if err := clone(base).Validate(); err != nil {
		t.Errorf("the unchanged manifest is invalid: %v", err)
	}
}

func TestValidateNeverComparesWithTheSupportedVersions(t *testing.T) {
	m := clone(build(t, input(t)).Manifest)
	m.SchemaVersion = 9
	m.WorkflowID = "elsewhere"
	m.WorkflowVersion = 42
	m.WorkflowDigest = "sha256:" + strings.Repeat("c", 64)
	m.EventSchemaVersion = 8
	m.ConfigSchemaVersion = 7
	m.EngineVersion = "far-future"
	if err := m.Validate(); err != nil {
		t.Errorf("Validate compared a version with the supported one: %v", err)
	}
}

func TestCheckCompatible(t *testing.T) {
	m := build(t, input(t)).Manifest
	if err := CheckCompatible(m, Current()); err != nil {
		t.Fatalf("equal versions: %v", err)
	}
	// The engine version is recorded, not compared.
	m2 := clone(m)
	m2.EngineVersion = "a completely different engine"
	if err := CheckCompatible(m2, Current()); err != nil {
		t.Errorf("a different engine version string made the Run incompatible: %v", err)
	}

	changes := []struct {
		field    string
		recorded string
		change   func(*Versions)
	}{
		{"schemaVersion", strconv.Itoa(SchemaVersion), func(v *Versions) { v.ManifestSchema++ }},
		{"workflowId", fsm.WorkflowID, func(v *Versions) { v.WorkflowID = "other" }},
		{"workflowVersion", strconv.Itoa(fsm.WorkflowVersion), func(v *Versions) { v.WorkflowVersion++ }},
		{"workflowDigest", "sha256:" + fsm.Digest(), func(v *Versions) { v.WorkflowDigest = "sha256:" + strings.Repeat("0", 64) }},
		{"eventSchemaVersion", strconv.Itoa(domain.EventSchemaVersion), func(v *Versions) { v.EventSchema++ }},
		{"configSchemaVersion", strconv.Itoa(config.SchemaVersion), func(v *Versions) { v.ConfigSchema++ }},
	}
	for _, c := range changes {
		t.Run(c.field, func(t *testing.T) {
			supported := Current()
			c.change(&supported)
			err := CheckCompatible(m, supported)
			if !errors.Is(err, ErrIncompatible) {
				t.Fatalf("CheckCompatible = %v, want ErrIncompatible", err)
			}
			if errors.Is(err, ErrInvalidManifest) {
				t.Error("an incompatibility matches ErrInvalidManifest")
			}
			var ie *IncompatibleError
			if !errors.As(err, &ie) {
				t.Fatalf("error %T is not an *IncompatibleError", err)
			}
			if len(ie.Mismatches) != 1 || ie.Mismatches[0].Field != c.field || ie.Mismatches[0].Recorded != c.recorded {
				t.Errorf("mismatches = %+v, want only %s recorded as %s", ie.Mismatches, c.field, c.recorded)
			}
			msg := err.Error()
			for _, want := range []string{c.field, "resumption is refused", "no migration procedure"} {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not mention %q", msg, want)
				}
			}
		})
	}

	t.Run("every mismatch is listed", func(t *testing.T) {
		supported := Versions{ManifestSchema: 5, WorkflowID: "w", WorkflowVersion: 6, WorkflowDigest: "sha256:" + strings.Repeat("1", 64), EventSchema: 7, ConfigSchema: 8}
		err := CheckCompatible(m, supported)
		var ie *IncompatibleError
		if !errors.As(err, &ie) || len(ie.Mismatches) != 6 {
			t.Fatalf("CheckCompatible = %v", err)
		}
		for _, c := range changes {
			if !strings.Contains(err.Error(), c.field) {
				t.Errorf("message does not list %s: %v", c.field, err)
			}
		}
		if got := ie.Mismatches[0]; got.Supported != "5" || got.Recorded != strconv.Itoa(SchemaVersion) {
			t.Errorf("first mismatch = %+v", got)
		}
	})
	t.Run("a zero supported value is a mismatch", func(t *testing.T) {
		if err := CheckCompatible(m, Versions{}); !errors.Is(err, ErrIncompatible) {
			t.Errorf("CheckCompatible(m, Versions{}) = %v", err)
		}
	})
}

func TestIncompatibleErrorMatchesOnlyItsSentinel(t *testing.T) {
	err := error(&IncompatibleError{Mismatches: []Mismatch{{Field: "x", Recorded: "1", Supported: "2"}}})
	if !errors.Is(err, ErrIncompatible) {
		t.Error("an *IncompatibleError does not match ErrIncompatible")
	}
	for _, other := range []error{ErrInvalidManifest, config.ErrInvalidConfig, domain.ErrUnsupportedEventSchema, errors.New("x")} {
		if errors.Is(err, other) {
			t.Errorf("an *IncompatibleError matches %v", other)
		}
	}
	wrapped := fmt.Errorf("open the Run: %w", err)
	if !errors.Is(wrapped, ErrIncompatible) {
		t.Error("a wrapped *IncompatibleError does not match ErrIncompatible")
	}
}

func TestCompare(t *testing.T) {
	in := input(t)
	m := build(t, in).Manifest

	t.Run("unchanged", func(t *testing.T) {
		got, err := Compare(m, effective(t), roleDefs())
		if err != nil {
			t.Fatal(err)
		}
		if got.Any() || got.Config || got.Roles != nil {
			t.Errorf("Compare = %+v, want no change", got)
		}
	})
	t.Run("a changed limit", func(t *testing.T) {
		cur := effective(t)
		replans := *cur.Execution.MaxReplans + 1
		cur.Execution.MaxReplans = &replans
		got, err := Compare(m, cur, roleDefs())
		if err != nil {
			t.Fatal(err)
		}
		if !got.Config || len(got.Roles) != 0 || !got.Any() {
			t.Errorf("Compare = %+v, want only the configuration changed", got)
		}
	})
	t.Run("a changed setting that is not a limit", func(t *testing.T) {
		cur := effective(t)
		cur.Agents.Planner = &config.Agent{Model: "other-model"}
		got, err := Compare(m, cur, roleDefs())
		if err != nil || !got.Config {
			t.Errorf("Compare = %+v, %v", got, err)
		}
	})
	t.Run("a changed planner definition", func(t *testing.T) {
		defs := roleDefs()
		defs[1].Content = []byte("a new planner definition")
		got, err := Compare(m, effective(t), defs)
		if err != nil {
			t.Fatal(err)
		}
		if got.Config || !reflect.DeepEqual(got.Roles, []domain.Role{domain.RolePlanner}) || !got.Any() {
			t.Errorf("Compare = %+v, want only the planner", got)
		}
	})
	t.Run("several changes", func(t *testing.T) {
		defs := roleDefs()
		defs[3].Content = []byte("e")
		defs[0].Content = []byte("c")
		cur := effective(t)
		cur.Execution.Timeout = "1h"
		got, err := Compare(m, cur, defs)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Config || !reflect.DeepEqual(got.Roles, []domain.Role{domain.RoleCoordinator, domain.RoleEvaluator}) {
			t.Errorf("Compare = %+v", got)
		}
	})
	t.Run("a definition that changes back is no change", func(t *testing.T) {
		defs := roleDefs()
		got, err := Compare(m, effective(t), defs)
		if err != nil || got.Any() {
			t.Errorf("Compare = %+v, %v", got, err)
		}
	})
	t.Run("nil roles skip the role comparison", func(t *testing.T) {
		got, err := Compare(m, effective(t), nil)
		if err != nil || got.Any() {
			t.Errorf("Compare = %+v, %v", got, err)
		}
		cur := effective(t)
		cur.Execution.Timeout = "1h"
		got, err = Compare(m, cur, nil)
		if err != nil || !got.Config || got.Roles != nil {
			t.Errorf("Compare = %+v, %v", got, err)
		}
	})
	t.Run("the pieces", func(t *testing.T) {
		changed, err := CompareConfig(m, effective(t))
		if err != nil || changed {
			t.Errorf("CompareConfig = %v, %v", changed, err)
		}
		defs := roleDefs()
		defs[2].Content = []byte("different")
		roles, err := CompareRoles(m, defs)
		if err != nil || !reflect.DeepEqual(roles, []domain.Role{domain.RoleImplementer}) {
			t.Errorf("CompareRoles = %v, %v", roles, err)
		}
	})
	t.Run("invalid inputs", func(t *testing.T) {
		defs := roleDefs()
		if _, err := Compare(m, effective(t), defs[:3]); !errors.Is(err, domain.ErrInvalidRoleDefinition) {
			t.Errorf("three definitions: %v", err)
		}
		if _, err := CompareRoles(m, []domain.RoleDefinition{}); !errors.Is(err, domain.ErrInvalidRoleDefinition) {
			t.Errorf("an empty list of definitions: %v", err)
		}
		bad := clone(m)
		bad.RoleDefinitionsDigest = "sha256:" + strings.Repeat("0", 64)
		if _, err := Compare(bad, effective(t), defs); !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("an invalid manifest: %v", err)
		}
		if _, err := CompareConfig(bad, effective(t)); !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("CompareConfig with an invalid manifest: %v", err)
		}
		if _, err := CompareRoles(bad, defs); !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("CompareRoles with an invalid manifest: %v", err)
		}
	})
}

func TestContractTypes(t *testing.T) {
	for _, v := range []any{Manifest{}, RoleDefinitionRef{}, RuntimeRecord{}, AgentRecord{}, RepositoryRecord{}} {
		typ := reflect.TypeOf(v)
		t.Run(typ.Name(), func(t *testing.T) {
			if err := strictjson.CheckContractType(typ); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestChangesAny(t *testing.T) {
	for _, tt := range []struct {
		c    Changes
		want bool
	}{
		{Changes{}, false},
		{Changes{Config: true}, true},
		{Changes{Roles: []domain.Role{domain.RolePlanner}}, true},
		{Changes{Roles: []domain.Role{}}, false},
	} {
		if got := tt.c.Any(); got != tt.want {
			t.Errorf("%+v.Any() = %v", tt.c, got)
		}
	}
}

// ---------------------------------------------------------------------------
// Runtime and agent records (M1a)
// ---------------------------------------------------------------------------

// runtimeRecords returns two records in the order of their names: a runtime
// with a version and environment names, and one with neither.
func runtimeRecords() []RuntimeRecord {
	return []RuntimeRecord{
		{Name: "claude-code", Version: "2.1.150 (Claude Code)", Environment: []string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS", "HOME", "LANG", "PATH"}},
		{Name: "codex", Environment: []string{}},
	}
}

// agentRecords returns one record per role, with settings that differ between
// the roles.
func agentRecords() []AgentRecord {
	roles := domain.Roles()
	out := make([]AgentRecord, len(roles))
	for i, r := range roles {
		out[i] = AgentRecord{
			Role: r, Runtime: "claude-code", HostCustomization: domain.CustomizationInherit,
			DelegationEnforced: i%2 == 0, StepCap: true, CostCap: i != 1,
		}
	}
	out[3].HostCustomization = domain.CustomizationIsolated
	out[2].Runtime = "codex"
	out[2].IsolationUnavailable = true
	return out
}

// recordedInput is input with runtime and agent records.
func recordedInput(t *testing.T) BuildInput {
	t.Helper()
	in := input(t)
	in.Runtimes = runtimeRecords()
	in.Agents = agentRecords()
	return in
}

func TestBuildRecordsRuntimesAndAgents(t *testing.T) {
	f := build(t, recordedInput(t))
	if !reflect.DeepEqual(f.Manifest.Runtimes, runtimeRecords()) || !reflect.DeepEqual(f.Manifest.Agents, agentRecords()) {
		t.Errorf("the manifest records %+v and %+v", f.Manifest.Runtimes, f.Manifest.Agents)
	}
	// manifest.json is the encoding of the manifest and decodes to it again,
	// empty environment lists and the absent version of the second runtime included.
	data := f.Files[len(f.Files)-1].Data
	m, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(m, f.Manifest) {
		t.Errorf("the decoded manifest differs:\n%+v\n%+v", m, f.Manifest)
	}
	again, err := strictjson.EncodeIndent(m)
	if err != nil || !bytes.Equal(again, data) {
		t.Errorf("manifest.json does not survive a decode and encode (%v)", err)
	}
	for _, want := range []string{`"runtimes": [`, `"agents": [`, `"environment": []`, `"hostCustomization": "isolated"`, `"isolationUnavailable": true`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("manifest.json does not contain %s:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), `"version": ""`) {
		t.Errorf("an absent version is written as an empty string:\n%s", data)
	}
	// The other files do not depend on the records.
	plain := build(t, input(t))
	for i := range plain.Files[:len(plain.Files)-1] {
		if !bytes.Equal(plain.Files[i].Data, f.Files[i].Data) {
			t.Errorf("file %s changed with the records", plain.Files[i].Path)
		}
	}
}

func TestBuildCopiesRuntimeAndAgentRecords(t *testing.T) {
	in := recordedInput(t)
	f := build(t, in)
	want := build(t, recordedInput(t))

	// Changing the input afterwards does not change the result.
	in.Runtimes[0].Name = "changed"
	in.Runtimes[0].Environment[0] = "CHANGED"
	in.Agents[0].Runtime = "changed"
	in.Agents[1].CostCap = true
	if !reflect.DeepEqual(f, want) {
		t.Error("the result changed with the input")
	}

	// Changing the result does not change the input.
	in = recordedInput(t)
	f = build(t, in)
	f.Manifest.Runtimes[0].Environment[0] = "CHANGED"
	f.Manifest.Runtimes[1].Name = "changed"
	f.Manifest.Agents[0].Runtime = "changed"
	if !reflect.DeepEqual(in.Runtimes, runtimeRecords()) || !reflect.DeepEqual(in.Agents, agentRecords()) {
		t.Error("the records of the input changed with the result")
	}
	if again := build(t, in); !reflect.DeepEqual(again, want) {
		t.Error("a later build is affected by changes to an earlier result")
	}

	// An absent list, and a record with an absent environment, are empty lists.
	in = input(t)
	in.Runtimes = []RuntimeRecord{{Name: "claude-code"}}
	f = build(t, in)
	if f.Manifest.Runtimes[0].Environment == nil || f.Manifest.Agents == nil || len(f.Manifest.Agents) != 0 {
		t.Errorf("runtimes = %#v, agents = %#v; want empty lists, not nil", f.Manifest.Runtimes, f.Manifest.Agents)
	}
	m, err := Decode(f.Files[len(f.Files)-1].Data)
	if err != nil || !reflect.DeepEqual(m, f.Manifest) {
		t.Errorf("the manifest does not decode to itself: %v\n%+v\n%+v", err, m, f.Manifest)
	}
}

func TestBuildRejectsInvalidRuntimeAndAgentRecords(t *testing.T) {
	for name, mutate := range map[string]func(*BuildInput){
		"unsorted runtimes": func(in *BuildInput) { in.Runtimes[0], in.Runtimes[1] = in.Runtimes[1], in.Runtimes[0] },
		"an agent naming an unlisted runtime": func(in *BuildInput) {
			in.Agents[0].Runtime = "elsewhere"
		},
		"three agents":              func(in *BuildInput) { in.Agents = in.Agents[:3] },
		"agents in the wrong order": func(in *BuildInput) { in.Agents[0], in.Agents[1] = in.Agents[1], in.Agents[0] },
		"agents without runtimes":   func(in *BuildInput) { in.Runtimes = nil },
	} {
		t.Run(name, func(t *testing.T) {
			in := recordedInput(t)
			mutate(&in)
			got, err := Build(in)
			if !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, strictjson.ErrInvalidValue) {
				t.Fatalf("Build error = %v, want an invalid manifest error", err)
			}
			if got.Files != nil || got.Manifest.RunID != "" {
				t.Errorf("Build returned %+v with an error", got)
			}
		})
	}
}

func TestValidateRejectsRuntimeAndAgentRecords(t *testing.T) {
	base := build(t, recordedInput(t)).Manifest
	longVersion := strings.Repeat("v", maxHostVersionBytes+1)
	names := make([]string, maxEnvironmentNames+1)
	for i := range names {
		names[i] = fmt.Sprintf("V%05d", i) // sorted, unique and valid, but too many
	}
	tests := []struct {
		name    string
		mutate  func(*Manifest)
		pointer string
	}{
		{"runtimes out of order", func(m *Manifest) { m.Runtimes[0], m.Runtimes[1] = m.Runtimes[1], m.Runtimes[0] }, "/runtimes/1/name"},
		{"duplicate runtime", func(m *Manifest) { m.Runtimes[1].Name = m.Runtimes[0].Name }, "/runtimes/1/name"},
		{"runtime name empty", func(m *Manifest) { m.Runtimes[0].Name = "" }, "/runtimes/0/name"},
		{"runtime name upper case", func(m *Manifest) { m.Runtimes[0].Name = "Claude" }, "/runtimes/0/name"},
		{"runtime name starts with a digit", func(m *Manifest) { m.Runtimes[1].Name = "9codex" }, "/runtimes/1/name"},
		{"runtime name with an underscore", func(m *Manifest) { m.Runtimes[1].Name = "co_dex" }, "/runtimes/1/name"},
		{"runtime name too long", func(m *Manifest) { m.Runtimes[1].Name = "z" + strings.Repeat("a", maxRuntimeNameBytes) }, "/runtimes/1/name"},
		{"version too long", func(m *Manifest) { m.Runtimes[0].Version = longVersion }, "/runtimes/0/version"},
		{"version with a newline", func(m *Manifest) { m.Runtimes[0].Version = "2.1\n3" }, "/runtimes/0/version"},
		{"version with DEL", func(m *Manifest) { m.Runtimes[1].Version = "2.1\x7f" }, "/runtimes/1/version"},
		{"version not UTF-8", func(m *Manifest) { m.Runtimes[1].Version = "\xff" }, "/runtimes/1/version"},
		{"environment out of order", func(m *Manifest) {
			m.Runtimes[0].Environment[0], m.Runtimes[0].Environment[1] = "HOME", "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"
		}, "/runtimes/0/environment/1"},
		{"duplicate environment name", func(m *Manifest) { m.Runtimes[0].Environment[3] = "LANG" }, "/runtimes/0/environment/3"},
		{"environment name with a dash", func(m *Manifest) { m.Runtimes[0].Environment[3] = "PA-TH" }, "/runtimes/0/environment/3"},
		{"environment name starts with a digit", func(m *Manifest) { m.Runtimes[1].Environment = []string{"1A"} }, "/runtimes/1/environment/0"},
		{"environment name empty", func(m *Manifest) { m.Runtimes[1].Environment = []string{""} }, "/runtimes/1/environment/0"},
		{"environment name holds a value", func(m *Manifest) { m.Runtimes[1].Environment = []string{"HOME=/home/user"} }, "/runtimes/1/environment/0"},
		{"environment name too long", func(m *Manifest) {
			m.Runtimes[1].Environment = []string{"A" + strings.Repeat("B", maxEnvironmentNameBytes)}
		}, "/runtimes/1/environment/0"},
		{"too many environment names", func(m *Manifest) { m.Runtimes[1].Environment = names }, "/runtimes/1/environment"},

		{"three agents", func(m *Manifest) { m.Agents = m.Agents[:3] }, "/agents"},
		{"five agents", func(m *Manifest) { m.Agents = append(m.Agents, m.Agents[0]) }, "/agents"},
		{"agents in the wrong order", func(m *Manifest) { m.Agents[0], m.Agents[1] = m.Agents[1], m.Agents[0] }, "/agents/0/role"},
		{"duplicate role", func(m *Manifest) { m.Agents[3].Role = domain.RoleCoordinator }, "/agents/3/role"},
		{"unknown role", func(m *Manifest) { m.Agents[1].Role = "reviewer" }, "/agents/1/role"},
		{"agent runtime unlisted", func(m *Manifest) { m.Agents[1].Runtime = "elsewhere" }, "/agents/1/runtime"},
		{"agent runtime empty", func(m *Manifest) { m.Agents[0].Runtime = "" }, "/agents/0/runtime"},
		{"agent runtime of another case", func(m *Manifest) { m.Agents[0].Runtime = "Claude-Code" }, "/agents/0/runtime"},
		{"empty customization", func(m *Manifest) { m.Agents[0].HostCustomization = "" }, "/agents/0/hostCustomization"},
		{"invalid customization", func(m *Manifest) { m.Agents[2].HostCustomization = "none" }, "/agents/2/hostCustomization"},
		{"agents without runtimes", func(m *Manifest) { m.Runtimes = []RuntimeRecord{} }, "/agents/0/runtime"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := clone(base)
			tt.mutate(&m)
			err := m.Validate()
			if !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, strictjson.ErrInvalidValue) {
				t.Fatalf("Validate = %v, want an invalid manifest error", err)
			}
			if got := pointerOf(err); got != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", got, tt.pointer, err)
			}
		})
	}
	if err := clone(base).Validate(); err != nil {
		t.Errorf("the unchanged manifest is invalid: %v", err)
	}
}

func TestValidateAcceptsRuntimeAndAgentRecords(t *testing.T) {
	base := build(t, recordedInput(t)).Manifest
	tests := []struct {
		name   string
		mutate func(*Manifest)
	}{
		{"no runtimes and no agents", func(m *Manifest) { m.Runtimes, m.Agents = []RuntimeRecord{}, []AgentRecord{} }},
		{"nil lists", func(m *Manifest) { m.Runtimes, m.Agents = nil, nil }},
		{"runtimes without agents", func(m *Manifest) { m.Agents = nil }},
		{"a runtime that no agent uses", func(m *Manifest) {
			for i := range m.Agents {
				m.Agents[i].Runtime = "claude-code"
			}
		}},
		{"a runtime with an empty environment and no version", func(m *Manifest) { m.Runtimes = []RuntimeRecord{{Name: "x", Environment: []string{}}}; m.Agents = nil }},
		{"a nil environment", func(m *Manifest) { m.Runtimes[1].Environment = nil }},
		{"the longest runtime name", func(m *Manifest) {
			m.Runtimes[1].Name = "z" + strings.Repeat("a", maxRuntimeNameBytes-1)
			m.Agents[2].Runtime = m.Runtimes[1].Name
		}},
		{"the longest version", func(m *Manifest) { m.Runtimes[0].Version = strings.Repeat("v", maxHostVersionBytes) }},
		{"a version with a space and non-ASCII text", func(m *Manifest) { m.Runtimes[0].Version = "2.1.150 (Claude Code) \u00e9" }},
		{"environment names with digits and underscores", func(m *Manifest) { m.Runtimes[1].Environment = []string{"A1", "A_1", "_X"} }},
		{"every combination of the flags", func(m *Manifest) {
			for i := range m.Agents {
				m.Agents[i].IsolationUnavailable = i&1 != 0
				m.Agents[i].DelegationEnforced = i&2 != 0
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := clone(base)
			tt.mutate(&m)
			if err := m.Validate(); err != nil {
				t.Errorf("Validate = %v", err)
			}
		})
	}
}

func TestDecodeRuntimeAndAgentMembersStrictly(t *testing.T) {
	valid := build(t, recordedInput(t)).Files
	data := valid[len(valid)-1].Data
	if _, err := Decode(data); err != nil {
		t.Fatalf("Decode of a valid manifest with records: %v", err)
	}
	runtimeAt := func(m map[string]any, i int) map[string]any { return m["runtimes"].([]any)[i].(map[string]any) }
	agentAt := func(m map[string]any, i int) map[string]any { return m["agents"].([]any)[i].(map[string]any) }
	type tc struct {
		name    string
		data    []byte
		want    error
		pointer string
	}
	tests := []tc{
		{"missing name", edit(t, data, func(m map[string]any) { delete(runtimeAt(m, 0), "name") }), strictjson.ErrMissingMember, "/runtimes/0/name"},
		{"missing environment", edit(t, data, func(m map[string]any) { delete(runtimeAt(m, 1), "environment") }), strictjson.ErrMissingMember, "/runtimes/1/environment"},
		{"null environment", withNull(edit(t, data, func(m map[string]any) { runtimeAt(m, 0)["environment"] = nullMark })), strictjson.ErrNull, "/runtimes/0/environment"},
		{"null version", withNull(edit(t, data, func(m map[string]any) { runtimeAt(m, 0)["version"] = nullMark })), strictjson.ErrNull, "/runtimes/0/version"},
		{"version as a number", edit(t, data, func(m map[string]any) { runtimeAt(m, 0)["version"] = 2 }), strictjson.ErrInvalidValue, "/runtimes/0/version"},
		{"environment as a string", edit(t, data, func(m map[string]any) { runtimeAt(m, 0)["environment"] = "HOME" }), strictjson.ErrInvalidValue, "/runtimes/0/environment"},
		{"environment name as a number", edit(t, data, func(m map[string]any) { runtimeAt(m, 0)["environment"] = []any{1} }), strictjson.ErrInvalidValue, "/runtimes/0/environment/0"},
		{"unknown runtime member", edit(t, data, func(m map[string]any) { runtimeAt(m, 0)["path"] = "/usr/bin/claude" }), strictjson.ErrUnknownMember, "/runtimes/0/path"},
		{"runtimes as an object", edit(t, data, func(m map[string]any) { m["runtimes"] = map[string]any{} }), strictjson.ErrInvalidValue, "/runtimes"},
		{"agents as an object", edit(t, data, func(m map[string]any) { m["agents"] = map[string]any{} }), strictjson.ErrInvalidValue, "/agents"},
		{"unknown agent member", edit(t, data, func(m map[string]any) { agentAt(m, 0)["extra"] = true }), strictjson.ErrUnknownMember, "/agents/0/extra"},
		{"unknown role", edit(t, data, func(m map[string]any) { agentAt(m, 0)["role"] = "reviewer" }), strictjson.ErrInvalidValue, "/agents/0/role"},
		{"unknown customization", edit(t, data, func(m map[string]any) { agentAt(m, 2)["hostCustomization"] = "none" }), strictjson.ErrInvalidValue, "/agents/2/hostCustomization"},
		{"null customization", withNull(edit(t, data, func(m map[string]any) { agentAt(m, 2)["hostCustomization"] = nullMark })), strictjson.ErrNull, "/agents/2/hostCustomization"},
		{"duplicate agent member", []byte(strings.Replace(string(data), `"stepCap":`, `"stepCap":true,"stepCap":`, 1)), strictjson.ErrDuplicateMember, "/agents/0/stepCap"},
	}
	for _, member := range []string{"role", "runtime", "hostCustomization", "isolationUnavailable", "delegationEnforced", "stepCap", "costCap"} {
		tests = append(tests,
			tc{"missing agent " + member, edit(t, data, func(m map[string]any) { delete(agentAt(m, 1), member) }), strictjson.ErrMissingMember, "/agents/1/" + member},
			tc{"null agent " + member, withNull(edit(t, data, func(m map[string]any) { agentAt(m, 1)[member] = nullMark })), strictjson.ErrNull, "/agents/1/" + member},
		)
		if member != "role" && member != "runtime" && member != "hostCustomization" {
			tests = append(tests, tc{"agent " + member + " as a string", edit(t, data, func(m map[string]any) { agentAt(m, 1)[member] = "true" }), strictjson.ErrInvalidValue, "/agents/1/" + member})
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decode(tt.data)
			if !errors.Is(err, tt.want) || !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("Decode error = %v, want %v and ErrInvalidManifest", err, tt.want)
			}
			if p := pointerOf(err); p != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", p, tt.pointer, err)
			}
			if !reflect.DeepEqual(got, Manifest{}) {
				t.Errorf("Decode returned a non-zero value with an error: %+v", got)
			}
		})
	}

	// A semantic violation of a decoded record is reported by Validate through Decode.
	_, err := Decode(edit(t, data, func(m map[string]any) { agentAt(m, 0)["runtime"] = "elsewhere" }))
	if !errors.Is(err, ErrInvalidManifest) || pointerOf(err) != "/agents/0/runtime" {
		t.Errorf("Decode of an agent that names an unlisted runtime = %v", err)
	}
	// A manifest of the version before has no runtimes and agents; it is an incompatibility, not a decode error.
	_, err = Decode(edit(t, data, func(m map[string]any) {
		delete(m, "runtimes")
		delete(m, "agents")
		m["schemaVersion"] = SchemaVersion - 1
	}))
	if !errors.Is(err, ErrIncompatible) || errors.Is(err, ErrInvalidManifest) {
		t.Errorf("Decode of a manifest of the previous schema version = %v, want an incompatibility", err)
	}
}

func TestCompareRuntimes(t *testing.T) {
	m := build(t, recordedInput(t)).Manifest
	recorded := map[string]string{"claude-code": "2.1.150 (Claude Code)", "codex": ""}
	tests := []struct {
		name    string
		current map[string]string
		want    []RuntimeChange
	}{
		{"nil", nil, nil},
		{"empty", map[string]string{}, nil},
		{"unchanged", recorded, nil},
		{"only one runtime observed", map[string]string{"claude-code": "2.1.150 (Claude Code)"}, nil},
		{"changed", map[string]string{"claude-code": "2.2.0 (Claude Code)", "codex": ""},
			[]RuntimeChange{{Runtime: "claude-code", Recorded: "2.1.150 (Claude Code)", Current: "2.2.0 (Claude Code)"}}},
		{"a version appears where none was recorded", map[string]string{"codex": "0.9"},
			[]RuntimeChange{{Runtime: "codex", Recorded: "", Current: "0.9"}}},
		{"a recorded version is no longer reported", map[string]string{"claude-code": ""},
			[]RuntimeChange{{Runtime: "claude-code", Recorded: "2.1.150 (Claude Code)", Current: ""}}},
		{"not recorded", map[string]string{"zeta": "1.0", "alpha": "2.0"},
			[]RuntimeChange{{Runtime: "alpha", Current: "2.0"}, {Runtime: "zeta", Current: "1.0"}}},
		{"not recorded and observed without a version", map[string]string{"alpha": ""},
			[]RuntimeChange{{Runtime: "alpha"}}},
		{"sorted by name", map[string]string{"zeta": "1", "codex": "1", "claude-code": "1", "alpha": "1"},
			[]RuntimeChange{
				{Runtime: "alpha", Current: "1"},
				{Runtime: "claude-code", Recorded: "2.1.150 (Claude Code)", Current: "1"},
				{Runtime: "codex", Current: "1"},
				{Runtime: "zeta", Current: "1"},
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := maps.Clone(tt.current)
			if got := CompareRuntimes(m, tt.current); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CompareRuntimes = %+v, want %+v", got, tt.want)
			}
			if !maps.Equal(before, tt.current) {
				t.Error("CompareRuntimes changed its argument")
			}
		})
	}
	t.Run("a manifest without runtimes", func(t *testing.T) {
		empty := build(t, input(t)).Manifest
		if got := CompareRuntimes(empty, nil); got != nil {
			t.Errorf("CompareRuntimes with nothing observed = %+v", got)
		}
		want := []RuntimeChange{{Runtime: "claude-code", Recorded: "", Current: "2.1.150"}}
		if got := CompareRuntimes(empty, map[string]string{"claude-code": "2.1.150"}); !reflect.DeepEqual(got, want) {
			t.Errorf("CompareRuntimes = %+v, want %+v", got, want)
		}
	})
	t.Run("the manifest is not changed", func(t *testing.T) {
		before := clone(m)
		CompareRuntimes(m, map[string]string{"claude-code": "9"})
		if !reflect.DeepEqual(before, m) {
			t.Error("CompareRuntimes changed the manifest")
		}
	})
	t.Run("two calls agree", func(t *testing.T) {
		cur := map[string]string{"b": "1", "a": "2", "claude-code": "3"}
		if !reflect.DeepEqual(CompareRuntimes(m, cur), CompareRuntimes(m, cur)) {
			t.Error("two calls differ")
		}
	})
}

// ---------------------------------------------------------------------------
// The repository record and the frozen plan (M1b)
// ---------------------------------------------------------------------------

// testPlan stands in for the bytes of a hand-written plan: the package does not
// interpret them.
var testPlan = []byte("{\n  \"schemaVersion\": 1\n}\n")

// repositoryRecord returns a valid record for testRunID: a repository under
// /home/user and a workspace root beside it.
func repositoryRecord() RepositoryRecord {
	return RepositoryRecord{
		Root:           "/home/user/project",
		BaseCommit:     "0123456789abcdef0123456789abcdef01234567",
		BaseRef:        "refs/heads/main",
		Dirty:          true,
		IntegrationRef: domain.IntegrationRef(testRunID),
		WorkspaceRoot:  "/home/user/.local/state/bellona/runs/" + string(testRunID) + "/worktrees",
	}
}

// pipelineInput is input with a repository record and a plan.
func pipelineInput(t *testing.T) BuildInput {
	t.Helper()
	in := input(t)
	r := repositoryRecord()
	in.Repository = &r
	in.Plan = slices.Clone(testPlan)
	return in
}

func TestBuildRecordsTheRepositoryAndTheFrozenPlan(t *testing.T) {
	in := pipelineInput(t)
	f := build(t, in)
	wantPaths := []string{
		"policy.json",
		"definitions/roles/coordinator.md", "definitions/roles/planner.md",
		"definitions/roles/implementer.md", "definitions/roles/evaluator.md",
		"definitions/plan.json",
		"manifest.json",
	}
	var gotPaths []string
	for _, file := range f.Files {
		gotPaths = append(gotPaths, file.Path)
	}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("file paths = %v, want %v", gotPaths, wantPaths)
	}
	files := fileMap(f)
	if !bytes.Equal(files[domain.PlanInputPath], testPlan) {
		t.Errorf("the frozen plan is not a verbatim copy:\n%q", files[domain.PlanInputPath])
	}
	m := f.Manifest
	wantRef := domain.ArtifactRef{Path: domain.PlanInputPath, Size: int64(len(testPlan)), SHA256: sum(testPlan)}
	if m.Plan != wantRef {
		t.Errorf("Plan = %+v, want %+v", m.Plan, wantRef)
	}
	if m.Repository != repositoryRecord() {
		t.Errorf("Repository = %+v, want %+v", m.Repository, repositoryRecord())
	}
	if m.SchemaVersion != 3 || SchemaVersion != 3 {
		t.Errorf("the manifest schema version is %d (constant %d), want 3", m.SchemaVersion, SchemaVersion)
	}
	if got := Current().ManifestSchema; got != SchemaVersion {
		t.Errorf("Current().ManifestSchema = %d, want %d", got, SchemaVersion)
	}
	// The manifest is the last file, decodes to the manifest, and holds both
	// members.
	data := f.Files[len(f.Files)-1].Data
	decoded, err := Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(decoded, m) {
		t.Errorf("the decoded manifest differs:\n%+v\n%+v", decoded, m)
	}
	for _, member := range []string{`"repository": {`, `"plan": {`, `"dirty": true`, `"baseRef": "refs/heads/main"`} {
		if !bytes.Contains(data, []byte(member)) {
			t.Errorf("manifest.json lacks %s:\n%s", member, data)
		}
	}
	// The plan is not part of the role definitions digest, and the build is
	// deterministic.
	if m.RoleDefinitionsDigest != build(t, input(t)).Manifest.RoleDefinitionsDigest {
		t.Error("the plan changed the role definitions digest")
	}
	again := build(t, pipelineInput(t))
	if !reflect.DeepEqual(again, f) {
		t.Error("two builds of the same input differ")
	}
	// The frozen bytes are a copy: changing the input afterwards changes nothing.
	in.Plan[0] = 'X'
	if !bytes.Equal(files[domain.PlanInputPath], testPlan) {
		t.Error("the frozen plan shares memory with the input")
	}
	if err := CheckCompatible(m, Current()); err != nil {
		t.Errorf("CheckCompatible: %v", err)
	}
}

func TestBuildWithoutARepositoryOrAPlanRecordsNeither(t *testing.T) {
	f := build(t, input(t))
	if f.Manifest.Repository != (RepositoryRecord{}) || !f.Manifest.Plan.IsZero() {
		t.Errorf("Repository = %+v, Plan = %+v", f.Manifest.Repository, f.Manifest.Plan)
	}
	data := f.Files[len(f.Files)-1].Data
	for _, member := range []string{`"repository"`, `"plan"`} {
		if bytes.Contains(data, []byte(member)) {
			t.Errorf("manifest.json holds an unset %s:\n%s", member, data)
		}
	}
	for _, file := range f.Files {
		if file.Path == domain.PlanInputPath {
			t.Error("a plan file was frozen without a plan")
		}
	}
	// Each one alone.
	in := input(t)
	in.Plan = testPlan
	onlyPlan := build(t, in)
	if onlyPlan.Manifest.Plan.IsZero() || onlyPlan.Manifest.Repository != (RepositoryRecord{}) {
		t.Errorf("a plan without a repository: %+v", onlyPlan.Manifest)
	}
	in = input(t)
	r := repositoryRecord()
	r.BaseRef, r.Dirty = "", false
	in.Repository = &r
	onlyRepository := build(t, in)
	if !onlyRepository.Manifest.Plan.IsZero() || onlyRepository.Manifest.Repository != r {
		t.Errorf("a repository without a plan: %+v", onlyRepository.Manifest)
	}
	data = onlyRepository.Files[len(onlyRepository.Files)-1].Data
	for _, member := range []string{`"baseRef"`, `"dirty"`, `"plan"`} {
		if bytes.Contains(data, []byte(member)) {
			t.Errorf("manifest.json holds an unset %s:\n%s", member, data)
		}
	}
	if _, err := Decode(data); err != nil {
		t.Errorf("Decode: %v", err)
	}
}

// repositoryRejections lists a defect of the repository record, and the JSON
// Pointer that names it. Both Build and Validate are held to it.
var repositoryRejections = []struct {
	name    string
	mutate  func(*RepositoryRecord)
	pointer string
}{
	{"an empty root", func(r *RepositoryRecord) { r.Root = "" }, "/repository/root"},
	{"a relative root", func(r *RepositoryRecord) { r.Root = "project" }, "/repository/root"},
	{"a root that is not clean", func(r *RepositoryRecord) { r.Root = "/home/user/../user/project" }, "/repository/root"},
	{"a root with a trailing slash", func(r *RepositoryRecord) { r.Root = "/home/user/project/" }, "/repository/root"},
	{"a root with a NUL byte", func(r *RepositoryRecord) { r.Root = "/home/user/pro\x00ject" }, "/repository/root"},
	{"a root that is not UTF-8", func(r *RepositoryRecord) { r.Root = "/home/user/pro\xffject" }, "/repository/root"},
	{"a root over 4096 bytes", func(r *RepositoryRecord) { r.Root = "/" + strings.Repeat("a", 4096) }, "/repository/root"},
	{"no base commit", func(r *RepositoryRecord) { r.BaseCommit = "" }, "/repository/baseCommit"},
	{"a base commit that is not hex", func(r *RepositoryRecord) { r.BaseCommit = "main" }, "/repository/baseCommit"},
	{"an abbreviated base commit", func(r *RepositoryRecord) { r.BaseCommit = r.BaseCommit[:12] }, "/repository/baseCommit"},
	{"an upper case base commit", func(r *RepositoryRecord) { r.BaseCommit = domain.CommitID(strings.ToUpper(string(r.BaseCommit))) }, "/repository/baseCommit"},
	{"a base ref that does not start with refs/", func(r *RepositoryRecord) { r.BaseRef = "main" }, "/repository/baseRef"},
	{"a base ref of HEAD", func(r *RepositoryRecord) { r.BaseRef = "HEAD" }, "/repository/baseRef"},
	{"a base ref with a newline", func(r *RepositoryRecord) { r.BaseRef = "refs/heads/a\nb" }, "/repository/baseRef"},
	{"a base ref with a DEL", func(r *RepositoryRecord) { r.BaseRef = "refs/heads/a\x7fb" }, "/repository/baseRef"},
	{"a base ref that is not UTF-8", func(r *RepositoryRecord) { r.BaseRef = "refs/heads/\xff" }, "/repository/baseRef"},
	{"a base ref over 1024 bytes", func(r *RepositoryRecord) { r.BaseRef = "refs/heads/" + strings.Repeat("a", 1024) }, "/repository/baseRef"},
	{"no integration ref", func(r *RepositoryRecord) { r.IntegrationRef = "" }, "/repository/integrationRef"},
	{"the integration ref of another Run", func(r *RepositoryRecord) { r.IntegrationRef = domain.IntegrationRef("run-fedcba9876543210") }, "/repository/integrationRef"},
	{"a candidate ref as the integration ref", func(r *RepositoryRecord) {
		r.IntegrationRef = domain.CandidateRef(testRunID, "attempt-0123456789abcdef")
	}, "/repository/integrationRef"},
	{"a user branch as the integration ref", func(r *RepositoryRecord) { r.IntegrationRef = "refs/heads/main" }, "/repository/integrationRef"},
	{"an empty workspace root", func(r *RepositoryRecord) { r.WorkspaceRoot = "" }, "/repository/workspaceRoot"},
	{"a relative workspace root", func(r *RepositoryRecord) { r.WorkspaceRoot = "worktrees" }, "/repository/workspaceRoot"},
	{"a workspace root that is not clean", func(r *RepositoryRecord) { r.WorkspaceRoot = "/home/user/./worktrees" }, "/repository/workspaceRoot"},
	{"the repository root as the workspace root", func(r *RepositoryRecord) { r.WorkspaceRoot = r.Root }, "/repository/workspaceRoot"},
	{"a workspace root inside the repository", func(r *RepositoryRecord) { r.WorkspaceRoot = r.Root + "/.bellona/worktrees" }, "/repository/workspaceRoot"},
	{"a workspace root in a directory of the repository", func(r *RepositoryRecord) { r.WorkspaceRoot = r.Root + "/a" }, "/repository/workspaceRoot"},
}

func TestBuildRejectsAnInvalidRepositoryRecord(t *testing.T) {
	for _, tt := range repositoryRejections {
		t.Run(tt.name, func(t *testing.T) {
			in := pipelineInput(t)
			tt.mutate(in.Repository)
			got, err := Build(in)
			if !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, strictjson.ErrInvalidValue) {
				t.Fatalf("Build error = %v, want an invalid manifest error", err)
			}
			if p := pointerOf(err); p != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", p, tt.pointer, err)
			}
			if got.Files != nil || got.Manifest.RunID != "" {
				t.Errorf("Build returned %+v with an error", got)
			}
		})
	}
	// A sibling directory whose name starts like the root is outside it.
	in := pipelineInput(t)
	in.Repository.WorkspaceRoot = in.Repository.Root + "-worktrees"
	build(t, in)
	in = pipelineInput(t)
	in.Repository.WorkspaceRoot = "/"
	build(t, in) // the file system root is not inside the repository
	// An empty record is not a record.
	in = pipelineInput(t)
	in.Repository = &RepositoryRecord{}
	if _, err := Build(in); !errors.Is(err, ErrInvalidManifest) {
		t.Errorf("Build of an empty repository record: %v", err)
	}
}

func TestValidateRejectsAnInvalidRepositoryRecord(t *testing.T) {
	base := build(t, pipelineInput(t)).Manifest
	for _, tt := range repositoryRejections {
		t.Run(tt.name, func(t *testing.T) {
			m := clone(base)
			tt.mutate(&m.Repository)
			err := m.Validate()
			if !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, strictjson.ErrInvalidValue) {
				t.Fatalf("Validate = %v, want an invalid manifest error", err)
			}
			if p := pointerOf(err); p != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", p, tt.pointer, err)
			}
			// Decode of the encoded form refuses it as well.
			if data, encErr := strictjson.Encode(m); encErr == nil {
				if _, err := Decode(data); !errors.Is(err, ErrInvalidManifest) {
					t.Errorf("Decode of the invalid manifest = %v", err)
				}
			}
		})
	}
	// The record is validated only when it is set: a record with only the dirty
	// flag is set, and invalid.
	m := clone(base)
	m.Repository = RepositoryRecord{Dirty: true}
	if err := m.Validate(); pointerOf(err) != "/repository/root" {
		t.Errorf("a record with only the dirty flag: %v", err)
	}
	// A repository record never fails for a missing plan, and the other way
	// round.
	m = clone(base)
	m.Plan = domain.ArtifactRef{}
	if err := m.Validate(); err != nil {
		t.Errorf("a repository without a plan: %v", err)
	}
	m = clone(base)
	m.Repository = RepositoryRecord{}
	if err := m.Validate(); err != nil {
		t.Errorf("a plan without a repository: %v", err)
	}
}

func TestValidateRejectsAnInvalidPlanReference(t *testing.T) {
	base := build(t, pipelineInput(t)).Manifest
	tests := []struct {
		name    string
		mutate  func(*domain.ArtifactRef)
		pointer string
	}{
		{"a plan at another path", func(r *domain.ArtifactRef) { r.Path = "plan.json" }, "/plan/path"},
		{"a plan under the plans directory", func(r *domain.ArtifactRef) { r.Path = domain.PlanPath(1) }, "/plan/path"},
		{"a role definition as the plan", func(r *domain.ArtifactRef) { r.Path = domain.RoleDefinitionPath(domain.RolePlanner) }, "/plan/path"},
		{"an invalid path", func(r *domain.ArtifactRef) { r.Path = "../definitions/plan.json" }, "/plan"},
		{"a malformed digest", func(r *domain.ArtifactRef) { r.SHA256 = "abc" }, "/plan"},
		{"an upper case digest", func(r *domain.ArtifactRef) { r.SHA256 = strings.ToUpper(strings.Repeat("ab", 32)) }, "/plan"},
		{"a negative size", func(r *domain.ArtifactRef) { r.Size = -1 }, "/plan"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := clone(base)
			tt.mutate(&m.Plan)
			err := m.Validate()
			if !errors.Is(err, ErrInvalidManifest) || !errors.Is(err, strictjson.ErrInvalidValue) {
				t.Fatalf("Validate = %v, want an invalid manifest error", err)
			}
			if p := pointerOf(err); p != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", p, tt.pointer, err)
			}
		})
	}
	// A plan that is present but empty is refused by Build.
	in := pipelineInput(t)
	in.Plan = []byte{}
	if _, err := Build(in); !errors.Is(err, ErrInvalidManifest) {
		t.Errorf("Build of an empty plan: %v", err)
	}
}

func TestDecodeRepositoryAndPlanMembersStrictly(t *testing.T) {
	valid := build(t, pipelineInput(t)).Files
	data := valid[len(valid)-1].Data
	if _, err := Decode(data); err != nil {
		t.Fatalf("Decode of a valid manifest: %v", err)
	}
	repo := func(m map[string]any) map[string]any { return m["repository"].(map[string]any) }
	type tc struct {
		name    string
		data    []byte
		want    error
		pointer string
	}
	var tests []tc
	for _, member := range []string{"root", "baseCommit", "integrationRef", "workspaceRoot"} {
		tests = append(tests,
			tc{"missing " + member, edit(t, data, func(m map[string]any) { delete(repo(m), member) }), strictjson.ErrMissingMember, "/repository/" + member},
			tc{"null " + member, withNull(edit(t, data, func(m map[string]any) { repo(m)[member] = nullMark })), strictjson.ErrNull, "/repository/" + member},
			tc{"wrong type of " + member, edit(t, data, func(m map[string]any) { repo(m)[member] = true }), strictjson.ErrInvalidValue, "/repository/" + member},
		)
	}
	for _, member := range []string{"baseRef", "dirty"} {
		tests = append(tests,
			tc{"null " + member, withNull(edit(t, data, func(m map[string]any) { repo(m)[member] = nullMark })), strictjson.ErrNull, "/repository/" + member},
		)
	}
	tests = append(tests,
		tc{"wrong type of baseRef", edit(t, data, func(m map[string]any) { repo(m)["baseRef"] = 1 }), strictjson.ErrInvalidValue, "/repository/baseRef"},
		tc{"wrong type of dirty", edit(t, data, func(m map[string]any) { repo(m)["dirty"] = "yes" }), strictjson.ErrInvalidValue, "/repository/dirty"},
		tc{"an unknown member of the repository", edit(t, data, func(m map[string]any) { repo(m)["extra"] = 1 }), strictjson.ErrUnknownMember, "/repository/extra"},
		tc{"null repository", withNull(edit(t, data, func(m map[string]any) { m["repository"] = nullMark })), strictjson.ErrNull, "/repository"},
		tc{"null plan", withNull(edit(t, data, func(m map[string]any) { m["plan"] = nullMark })), strictjson.ErrNull, "/plan"},
		tc{"a plan without a digest", edit(t, data, func(m map[string]any) { delete(m["plan"].(map[string]any), "sha256") }), strictjson.ErrMissingMember, "/plan/sha256"},
		tc{"an unknown member of the plan", edit(t, data, func(m map[string]any) { m["plan"].(map[string]any)["extra"] = 1 }), strictjson.ErrUnknownMember, "/plan/extra"},
		tc{"a plan at another path", edit(t, data, func(m map[string]any) { m["plan"].(map[string]any)["path"] = "plan.json" }), strictjson.ErrInvalidValue, "/plan/path"},
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decode(tt.data)
			if !errors.Is(err, tt.want) || !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("Decode error = %v, want %v and ErrInvalidManifest", err, tt.want)
			}
			if p := pointerOf(err); p != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", p, tt.pointer, err)
			}
			if !reflect.DeepEqual(got, Manifest{}) {
				t.Errorf("Decode returned a non-zero value with an error: %+v", got)
			}
		})
	}
	// The optional members of the repository may be absent.
	m := edit(t, data, func(m map[string]any) { delete(repo(m), "baseRef"); delete(repo(m), "dirty") })
	if _, err := Decode(m); err != nil {
		t.Errorf("Decode without the optional members: %v", err)
	}
}

// TestAManifestOfSchemaVersion2IsIncompatible: a Run that M1a recorded is
// refused, because version 3 added members and this engine writes none of
// those Runs.
func TestAManifestOfSchemaVersion2IsIncompatible(t *testing.T) {
	v2 := edit(t, manifestBytes(t), func(m map[string]any) { m["schemaVersion"] = 2; m["eventSchemaVersion"] = 2 })
	_, err := Decode(v2)
	var ie *IncompatibleError
	if !errors.As(err, &ie) || len(ie.Mismatches) != 1 || ie.Mismatches[0].Field != "schemaVersion" ||
		ie.Mismatches[0].Recorded != "2" || ie.Mismatches[0].Supported != "3" {
		t.Fatalf("Decode of a version 2 manifest = %v", err)
	}
	// The same, found by the check on the recorded versions, when a manifest of
	// another version was built for the test.
	in := input(t)
	in.Versions = Current()
	in.Versions.ManifestSchema = 2
	in.Versions.EventSchema = 2
	f := build(t, in)
	err = CheckCompatible(f.Manifest, Current())
	if !errors.As(err, &ie) {
		t.Fatalf("CheckCompatible = %v", err)
	}
	fields := make([]string, len(ie.Mismatches))
	for i, mm := range ie.Mismatches {
		fields[i] = mm.Field
	}
	if want := []string{"schemaVersion", "eventSchemaVersion"}; !slices.Equal(fields, want) {
		t.Errorf("mismatched fields = %v, want %v", fields, want)
	}
}
