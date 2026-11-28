package agents

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/localsource"
	"github.com/codefly-dev/core/resources"
	"gopkg.in/yaml.v3"
)

func TestAgentBuildPathsMatchLoader(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	for _, kind := range []resources.AgentKind{resources.ServiceAgent, resources.ModuleAgent, resources.ToolboxAgent, resources.ProviderAgent, resources.RunnableAgent} {
		t.Run(string(kind), func(t *testing.T) {
			manifest := agentYAML{Kind: string(kind), Publisher: "example.test", Name: "subject", Version: "1.2.3"}
			native, container, err := agentBuildPaths(t.Context(), &manifest)
			if err != nil {
				t.Fatal(err)
			}
			selected := &resources.Agent{Kind: kind, Publisher: manifest.Publisher, Name: manifest.Name, Version: manifest.Version}
			want, err := selected.Path(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if native != want {
				t.Fatalf("installed %s, loader expects %s", native, want)
			}
			relative, err := filepath.Rel(resources.CodeflyHomeDir(), native)
			if err != nil {
				t.Fatal(err)
			}
			if container != filepath.Join(resources.CodeflyHomeDir(), "containers", relative) {
				t.Fatalf("wrong container path %s", container)
			}
		})
	}
	if _, _, err := agentBuildPaths(t.Context(), &agentYAML{Kind: "codefly:unknown"}); err == nil {
		t.Fatal("unknown kind silently installed as a service")
	}
}

func TestSourceAuditKeepsPreparedDirectoryAndPrivatePackagerHome(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	t.Setenv("GOWORK", filepath.Join(t.TempDir(), "unrelated.work"))
	directory, home := t.TempDir(), t.TempDir()
	command := agentSourceAuditCommand(t.Context(), "codefly", directory, home)
	if command.Dir != directory {
		t.Fatalf("audit lost its prepared source directory: %s", command.Dir)
	}
	var homes, workspaces []string
	for _, value := range command.Env {
		if strings.HasPrefix(value, resources.CodeflyHomeEnv+"=") {
			homes = append(homes, value)
		}
		if strings.HasPrefix(value, "GOWORK=") {
			workspaces = append(workspaces, value)
		}
	}
	if len(homes) != 1 || homes[0] != resources.CodeflyHomeEnv+"="+home {
		t.Fatalf("audit used candidate/operator home instead of selected source packager: %v", homes)
	}
	if len(workspaces) != 1 || workspaces[0] != "GOWORK=off" {
		t.Fatalf("audit inherited unrelated workspace: %v", workspaces)
	}
	if strings.Join(command.Args[1:], " ") != "--timestamps=false audit service source --json --outdated=true --fail-on-vuln=false" {
		t.Fatalf("audit must return full evidence for the release policy: %v", command.Args)
	}
}

func TestFindMonorepoRoot(t *testing.T) {
	root := t.TempDir()

	// Root is detected by core/ being the codefly core module (its go.mod
	// declares module github.com/codefly-dev/core). The old top-level wool/
	// dir is gone, so detection keys off core/go.mod, not bare dirs.
	if err := os.MkdirAll(filepath.Join(root, "core"), 0o755); err != nil {
		t.Fatalf("mkdir core: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "core", "go.mod"),
		[]byte("module github.com/codefly-dev/core\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatalf("write core/go.mod: %v", err)
	}
	myagent := filepath.Join(root, "agents", "services", "myagent")
	if err := os.MkdirAll(myagent, 0o755); err != nil {
		t.Fatalf("mkdir myagent: %v", err)
	}

	got := findMonorepoRoot(myagent)
	if got != root {
		t.Errorf("findMonorepoRoot(%q) = %q, want %q", myagent, got, root)
	}

	// From root itself
	gotFromRoot := findMonorepoRoot(root)
	if gotFromRoot != root {
		t.Errorf("findMonorepoRoot(%q) = %q, want %q", root, gotFromRoot, root)
	}
}

func TestFindMonorepoRoot_NoMonorepo(t *testing.T) {
	dir := t.TempDir()
	// No wool/ or core/ subdirs
	got := findMonorepoRoot(dir)
	if got != "" {
		t.Errorf("findMonorepoRoot(%q) = %q, want \"\"", dir, got)
	}

	// Nested dir with no monorepo above
	nested := filepath.Join(dir, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	got = findMonorepoRoot(nested)
	if got != "" {
		t.Errorf("findMonorepoRoot(%q) = %q, want \"\"", nested, got)
	}
}

func TestAgentBuildResultSummary(t *testing.T) {
	r := &agentBuildResult{
		ag:     agentYAML{Name: "go", Version: "0.0.7"},
		native: 8700 * time.Millisecond,
		linux:  3600 * time.Millisecond,
	}
	want := "go:0.0.7 ✓ " + runtime.GOOS + " 8.7s · linux 3.6s"
	if got := r.summary(); got != want {
		t.Errorf("summary() = %q, want %q", got, want)
	}

	r.linuxFailed = true
	if got := r.summary(); !strings.Contains(got, "linux ✗") {
		t.Errorf("summary() with failed linux = %q, want it to contain \"linux ✗\"", got)
	}

	r2 := &agentBuildResult{
		ag:           agentYAML{Name: "go", Version: "0.0.7"},
		native:       8700 * time.Millisecond,
		linuxSkipped: true,
	}
	if got := r2.summary(); !strings.Contains(got, "linux skipped") {
		t.Errorf("summary() with skipped linux = %q, want it to contain \"linux skipped\"", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestBuildAgent_MissingYAML(t *testing.T) {
	dir := t.TempDir()
	err := buildAgent(context.Background(), dir, buildOptions{skipAudit: true})
	if err == nil {
		t.Fatal("buildAgent: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "agent.codefly.yaml") {
		t.Errorf("error %q does not contain \"agent.codefly.yaml\"", err.Error())
	}
}

func TestBuildAgent_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	// YAML with missing required fields (publisher, name, version)
	yamlContent := `kind: codefly:service
`
	if err := os.WriteFile(filepath.Join(dir, "agent.codefly.yaml"), []byte(yamlContent), 0o644); err != nil {
		t.Fatalf("write agent.codefly.yaml: %v", err)
	}
	err := buildAgent(context.Background(), dir, buildOptions{skipAudit: true})
	if err == nil {
		t.Fatal("buildAgent: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "publisher") && !strings.Contains(err.Error(), "name") && !strings.Contains(err.Error(), "version") {
		t.Errorf("error %q should mention missing required fields", err.Error())
	}
}

func TestAgentYAMLParsing(t *testing.T) {
	dir := t.TempDir()
	yamlContent := `publisher: codefly
kind: codefly:service
name: my-agent
version: 1.2.3
`
	yamlPath := filepath.Join(dir, "agent.codefly.yaml")
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o644); err != nil {
		t.Fatalf("write agent.codefly.yaml: %v", err)
	}

	data, err := os.ReadFile(yamlPath)
	if err != nil {
		t.Fatalf("read yaml: %v", err)
	}

	var ag agentYAML
	if err := yaml.Unmarshal(data, &ag); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}

	if ag.Publisher != "codefly" {
		t.Errorf("Publisher = %q, want \"codefly\"", ag.Publisher)
	}
	if ag.Kind != "codefly:service" {
		t.Errorf("Kind = %q, want \"codefly:service\"", ag.Kind)
	}
	if ag.Name != "my-agent" {
		t.Errorf("Name = %q, want \"my-agent\"", ag.Name)
	}
	if ag.Version != "1.2.3" {
		t.Errorf("Version = %q, want \"1.2.3\"", ag.Version)
	}
}

func TestAgentSourceSelectsExactNestedProject(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "modules", "documents", "services", "documents", "code")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(source, "go.mod"), "module documents\n")
	manifest := agentYAML{Source: &agentSource{
		Directory: "modules/documents/services/documents/code",
		Agent:     "codefly.dev/go:0.0.49",
	}}

	alias := filepath.Join(t.TempDir(), "linked-checkout")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	physicalSource, err := filepath.EvalSymlinks(source)
	if err != nil {
		t.Fatal(err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	canonical, _, err := resolveAgentSource(t.Context(), realRoot, &manifest)
	if err != nil || canonical != physicalSource {
		t.Fatalf("canonical checkout source = %q, %v; want %q", canonical, err, physicalSource)
	}
	dir, agent, err := resolveAgentSource(context.Background(), alias, &manifest)
	if err != nil {
		t.Fatal(err)
	}
	if dir != physicalSource || agent.Publisher != "codefly.dev" || agent.Name != "go" || agent.Version != "0.0.49" {
		t.Fatalf("resolved source = %q %+v", dir, agent)
	}
	prepared, err := prepareAgentSource(context.Background(), alias, &manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	if got := prepared.Service.Agent; got.Publisher != agent.Publisher || got.Name != agent.Name || got.Version != agent.Version {
		t.Fatalf("prepared source agent = %+v, want %+v", got, agent)
	}
	linked, err := filepath.EvalSymlinks(filepath.Join(prepared.Service.Dir(), "code"))
	if err != nil {
		t.Fatal(err)
	}
	if linked != physicalSource {
		t.Fatalf("prepared source = %q, want %q", linked, physicalSource)
	}
}

func TestAgentSourceRejectsIncompleteAndEscapingSelections(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "source"), "not a directory")
	tests := []struct {
		name   string
		source agentSource
		want   string
	}{
		{name: "missing directory", source: agentSource{Agent: "codefly.dev/go:0.0.49"}, want: "requires directory and agent"},
		{name: "missing agent", source: agentSource{Directory: "."}, want: "requires directory and agent"},
		{name: "parent escape", source: agentSource{Directory: "../source", Agent: "codefly.dev/go:0.0.49"}, want: "must stay inside"},
		{name: "absolute escape", source: agentSource{Directory: root, Agent: "codefly.dev/go:0.0.49"}, want: "must stay inside"},
		{name: "noncanonical version", source: agentSource{Directory: ".", Agent: "codefly.dev/go:v0.0.49"}, want: "not canonical"},
		{name: "file", source: agentSource{Directory: "source", Agent: "codefly.dev/go:0.0.49"}, want: "not a directory"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manifest := agentYAML{Source: &test.source}
			_, _, err := resolveAgentSource(context.Background(), root, &manifest)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("resolveAgentSource error = %v, want containing %q", err, test.want)
			}
		})
	}

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	manifest := agentYAML{Source: &agentSource{Directory: "linked", Agent: "codefly.dev/go:0.0.49"}}
	_, _, err := resolveAgentSource(context.Background(), root, &manifest)
	if err == nil || !strings.Contains(err.Error(), "resolves outside") {
		t.Fatalf("symlink escape error = %v", err)
	}
}

func TestAgentSourceAllowsRuntimeResolvedVersions(t *testing.T) {
	for _, spec := range []string{"example.test/unknown", "example.test/unknown:latest", "example.test/unknown:1.2.3"} {
		t.Run(spec, func(t *testing.T) {
			manifest := agentYAML{Source: &agentSource{Directory: ".", Agent: spec}}
			_, selected, err := resolveAgentSource(t.Context(), t.TempDir(), &manifest)
			if err != nil || selected == nil {
				t.Fatalf("selection %q: %v", spec, err)
			}
		})
	}
}

func TestBuildCommandReturnsErrors(t *testing.T) {
	if BuildCmd.RunE == nil || BuildCmd.Run != nil {
		t.Fatal("agent build must return errors through RunE")
	}
	if err := BuildCmd.Args(BuildCmd, []string{"extra"}); err == nil {
		t.Fatal("agent build accepted positional arguments")
	}
}

func TestBuildAllAgentsReturnsMalformedManifestError(t *testing.T) {
	root := t.TempDir()
	agentDir := filepath.Join(root, "broken")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(agentDir, "agent.codefly.yaml"), "name: [\n")
	if err := buildAllAgents(context.Background(), root, buildOptions{skipAudit: true}); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("malformed manifest error = %v", err)
	}
}

func TestBuildAgentsUsesOnlySelectedDirectoriesInSortedOrder(t *testing.T) {
	root := t.TempDir()
	var selected []string
	for _, name := range []string{"z-plugin", "a-plugin", "unselected-plugin"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "agent.codefly.yaml"), "name: [\n")
		if name != "unselected-plugin" {
			selected = append(selected, dir)
		}
	}

	err := BuildAgents(context.Background(), root, selected, BuildOptions{SkipAudit: true})
	if err == nil {
		t.Fatal("BuildAgents unexpectedly accepted malformed manifests")
	}
	message := err.Error()
	aPath := filepath.Join(root, "a-plugin", "agent.codefly.yaml")
	zPath := filepath.Join(root, "z-plugin", "agent.codefly.yaml")
	if aIndex, zIndex := strings.Index(message, aPath), strings.Index(message, zPath); aIndex < 0 || zIndex < 0 || aIndex > zIndex {
		t.Fatalf("BuildAgents error is not sorted by directory: %v", err)
	}
	if strings.Contains(message, "unselected-plugin") {
		t.Fatalf("BuildAgents inspected an unselected directory: %v", err)
	}
}

func TestBuildAgentsEmptySelectionIsNoop(t *testing.T) {
	if err := BuildAgents(context.Background(), t.TempDir(), nil, BuildOptions{SkipAudit: true}); err != nil {
		t.Fatalf("BuildAgents empty selection: %v", err)
	}
}

func TestBuildAllAgentsRequiresDiscoveredAgent(t *testing.T) {
	if err := BuildAllAgents(context.Background(), t.TempDir(), BuildOptions{SkipAudit: true}); err == nil {
		t.Fatal("BuildAllAgents unexpectedly accepted an empty root")
	}
}

func TestApplyAgentAuditPolicyGatesOnlyActionableFindings(t *testing.T) {
	agent := agentYAML{Name: "test", Version: "0.0.1"}
	response := &builderv1.AuditResponse{
		Tool: "plugin-scanner",
		Findings: []*builderv1.AuditFinding{
			{Id: "FIXED", Severity: builderv1.AuditFinding_HIGH, FixedVersion: "v1.2.3"},
			{Id: "UNPATCHED", Severity: builderv1.AuditFinding_CRITICAL},
		},
	}
	if err := applyAgentAuditPolicy(t.TempDir(), &agent, response, false); err != nil {
		t.Fatalf("informational audit unexpectedly failed: %v", err)
	}
	if err := applyAgentAuditPolicy(t.TempDir(), &agent, response, true); err == nil || !strings.Contains(err.Error(), "1 high/critical") {
		t.Fatalf("actionable audit gate error = %v", err)
	}
	response.Findings = response.Findings[1:]
	if err := applyAgentAuditPolicy(t.TempDir(), &agent, response, true); err != nil {
		t.Fatalf("unpatched finding should not fail release policy: %v", err)
	}
}

func TestAgentBuildWavesInstallSelectedSourcePackagerFirst(t *testing.T) {
	var agents []buildableAgent
	add := func(name, source string) {
		manifest := agentYAML{
			Publisher: "example.test", Kind: string(resources.ServiceAgent),
			Name: name, Version: "1.0.0", Source: &agentSource{Agent: source},
		}
		agents = append(agents, buildableAgent{dir: name, manifest: manifest})
	}
	add("consumer", "example.test/go:1.0.0")
	add("independent", "other.test/external:1.0.0")
	add("go", "self")
	waves, err := agentBuildWaves(t.Context(), agents)
	if err != nil {
		t.Fatal(err)
	}
	if len(waves) != 2 || len(waves[0]) != 2 || len(waves[1]) != 1 || waves[1][0] != (agentBuildStep{0, 2}) {
		t.Fatalf("unexpected build waves %v", waves)
	}
	add("recursive", "example.test/recursive:1.0.0")
	if _, err := agentBuildWaves(t.Context(), agents); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected packager cycle, got %v", err)
	}
}

func TestAgentBuildWavesResolveTheSelectedPackagerVersion(t *testing.T) {
	goDir := t.TempDir()
	const manifest = "kind: codefly:service\npublisher: codefly.dev\nname: go\nversion: 1.0.0\n"
	if err := os.WriteFile(filepath.Join(goDir, "agent.codefly.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	selection := &localsource.Selection{Checkouts: []localsource.Checkout{{Repository: "codefly-dev/service-go", Path: goDir}}}
	var packager agentYAML
	if err := yaml.Unmarshal([]byte(manifest), &packager); err != nil {
		t.Fatal(err)
	}
	packager.Source = &agentSource{Agent: "self"}
	consumer := agentYAML{Source: &agentSource{Agent: "go:0.9.0"}}
	waves, err := agentBuildWaves(localsource.WithSelection(t.Context(), selection), []buildableAgent{{dir: "consumer", manifest: consumer}, {dir: goDir, manifest: packager}})
	if err != nil {
		t.Fatal(err)
	}
	if len(waves) != 2 || len(waves[1]) != 1 || waves[1][0] != (agentBuildStep{0, 1}) {
		t.Fatalf("selected packager wasn't used: %v", waves)
	}
}
