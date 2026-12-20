package generate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/cli/pkg/conformance/conformancetest"
	"github.com/codefly-dev/cli/pkg/gitops"
	"github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/services"
	"github.com/codefly-dev/core/standards"
	googleproto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

func resetContractsFlags(t *testing.T) {
	t.Helper()
	prevOutput, prevCheck, prevFormat := contractsOutput, contractsCheck, contractsFormat
	contractsOutput, contractsCheck, contractsFormat = "", false, "text"
	t.Cleanup(func() {
		contractsOutput, contractsCheck, contractsFormat = prevOutput, prevCheck, prevFormat
	})
}

// captureStdout runs fn while collecting everything written to os.Stdout.
func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	runErr := fn()
	os.Stdout = old
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out, runErr
}

// saveFixtureWorkspace creates a workspace with a single module named
// moduleName, whose interface exposes service/endpoint. moduleDir and
// serviceDir are returned so the caller can add module.package.codefly.yaml
// or additional service files before the command runs.
func saveFixtureWorkspace(t *testing.T, ctx context.Context, moduleName string, iface *resources.ModuleInterface, service *resources.Service) (root, moduleDir string) {
	t.Helper()
	root = t.TempDir()
	workspace := &resources.Workspace{
		Name:    "test-workspace",
		Layout:  resources.LayoutKindModules,
		Modules: []*resources.ModuleReference{{Name: moduleName}},
	}
	if err := workspace.SaveToDirUnsafe(ctx, root); err != nil {
		t.Fatal(err)
	}

	moduleDir = filepath.Join(root, "modules", moduleName)
	module := &resources.Module{
		Kind:              resources.ModuleKind,
		Name:              moduleName,
		ServiceReferences: []*resources.ServiceReference{{Name: service.Name}},
		Interface:         iface,
	}
	module.WithDir(moduleDir)
	if err := module.Save(ctx); err != nil {
		t.Fatal(err)
	}

	service.WithDir(filepath.Join(moduleDir, "services", service.Name))
	if err := service.Save(ctx); err != nil {
		t.Fatal(err)
	}
	return root, moduleDir
}

func TestGenerateContractsRequiresInterface(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	workspace := &resources.Workspace{
		Name:    "test-workspace",
		Layout:  resources.LayoutKindModules,
		Modules: []*resources.ModuleReference{{Name: "billing"}},
	}
	if err := workspace.SaveToDirUnsafe(ctx, root); err != nil {
		t.Fatal(err)
	}
	moduleDir := filepath.Join(root, "modules", "billing")
	module := &resources.Module{Kind: resources.ModuleKind, Name: "billing"}
	module.WithDir(moduleDir)
	if err := module.Save(ctx); err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)
	resetContractsFlags(t)

	err := ContractsCmd.RunE(ContractsCmd, []string{"billing"})
	if err == nil {
		t.Fatal("expected an error for a module without an interface")
	}
	if !strings.Contains(err.Error(), "declares no interface") {
		t.Fatalf("error = %v, want it to contain %q", err, "declares no interface")
	}
}

func TestGenerateContractsPreservesPackageManifestComments(t *testing.T) {
	content := []byte(`kind: package
schema: codefly/module-package/v1
id: codefly/billing
version: 1.2.3
services:
  - name: api
    endpoints:
      - grpc
# billing's compliance claims
claims:
  - billing:read
  - billing:write
`)
	entries := map[string][]composition.ProvidedAPIContract{
		"api": {
			{
				Endpoint: "grpc",
				Kind:     composition.APIContractKindProtobuf,
				Package:  "billing.v1",
				Path:     "contracts/api/api/grpc/contract.binpb",
				Digest:   "sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			},
		},
	}

	updated, err := updatePackageManifestAPIContracts(content, entries)
	if err != nil {
		t.Fatalf("updatePackageManifestAPIContracts: %v", err)
	}

	want := `kind: package
schema: codefly/module-package/v1
id: codefly/billing
version: 1.2.3
services:
  - name: api
    endpoints:
      - grpc
    api-contracts:
      - endpoint: grpc
        kind: protobuf
        package: billing.v1
        path: contracts/api/api/grpc/contract.binpb
        digest: sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef
# billing's compliance claims
claims:
  - billing:read
  - billing:write
`
	got := string(updated)
	if got != want {
		t.Fatalf("output changed more than the inserted api-contracts block:\ngot:\n%s\nwant:\n%s", got, want)
	}

	again, err := updatePackageManifestAPIContracts(updated, entries)
	if err != nil {
		t.Fatalf("updatePackageManifestAPIContracts (second pass): %v", err)
	}
	if string(again) != got {
		t.Fatalf("re-running with the same entries is not idempotent:\nfirst:\n%s\nsecond:\n%s", got, again)
	}
}

func TestGenerateContractsSkipsNonContractEndpoints(t *testing.T) {
	ctx := context.Background()
	root, _ := saveFixtureWorkspace(t, ctx, "billing",
		&resources.ModuleInterface{
			Endpoints: []*resources.InterfaceEndpoint{
				{Service: "api", Endpoint: "web", Visibility: resources.VisibilityPublic},
			},
		},
		&resources.Service{
			Name:    "api",
			Version: "0.0.1",
			Endpoints: []*resources.Endpoint{
				{Name: "web", API: "http", Visibility: resources.VisibilityPublic, Exposure: resources.ExposureNone},
			},
		},
	)

	t.Chdir(root)
	resetContractsFlags(t)
	contractsFormat = "json"

	out, err := captureStdout(t, func() error {
		return ContractsCmd.RunE(ContractsCmd, []string{"billing"})
	})
	if err != nil {
		t.Fatalf("RunE: %v\noutput:\n%s", err, out)
	}
	if !strings.Contains(out, "api http) has no OpenAPI document; skipped") {
		t.Fatalf("output missing skip notice:\n%s", out)
	}

	var catalog composition.APIContractCatalog
	decoder := json.NewDecoder(strings.NewReader(out[strings.Index(out, "{"):]))
	if err := decoder.Decode(&catalog); err != nil {
		t.Fatalf("cannot parse catalog JSON: %v\noutput:\n%s", err, out)
	}
	if len(catalog.Endpoints) != 0 {
		t.Fatalf("catalog.Endpoints = %+v, want none", catalog.Endpoints)
	}
}

// A connect endpoint whose service has no proto carries no machine-readable
// contract. It must be skipped like http/tcp — a single such endpoint must not
// fail the whole export, and it must not even reach the Docker-backed
// descriptor build (so this runs without Docker).
func TestGenerateContractsSkipsConnectWithoutProto(t *testing.T) {
	ctx := context.Background()
	root, _ := saveFixtureWorkspace(t, ctx, "billing",
		&resources.ModuleInterface{
			Endpoints: []*resources.InterfaceEndpoint{
				{Service: "api", Endpoint: "connect", Visibility: resources.VisibilityPublic},
			},
		},
		&resources.Service{
			Name:    "api",
			Version: "0.0.1",
			Endpoints: []*resources.Endpoint{
				{Name: "connect", API: "connect", Visibility: resources.VisibilityPublic, Exposure: resources.ExposureNone},
			},
		},
	)

	t.Chdir(root)
	resetContractsFlags(t)
	contractsFormat = "json"

	out, err := captureStdout(t, func() error {
		return ContractsCmd.RunE(ContractsCmd, []string{"billing"})
	})
	if err != nil {
		t.Fatalf("RunE: %v\noutput:\n%s", err, out)
	}
	if !strings.Contains(out, "api connect) has no proto; skipped") {
		t.Fatalf("output missing connect skip notice:\n%s", out)
	}

	var catalog composition.APIContractCatalog
	decoder := json.NewDecoder(strings.NewReader(out[strings.Index(out, "{"):]))
	if err := decoder.Decode(&catalog); err != nil {
		t.Fatalf("cannot parse catalog JSON: %v\noutput:\n%s", err, out)
	}
	if len(catalog.Endpoints) != 0 {
		t.Fatalf("catalog.Endpoints = %+v, want none", catalog.Endpoints)
	}
}

// A package manifest without the contracts artifact root cannot carry what
// generate contracts writes. The refusal is returned, not logged, and names
// the manifest and the root to add; the manifest is left as it was.
func TestGenerateContractsNamesTheMissingArtifactRoot(t *testing.T) {
	ctx := context.Background()
	root, moduleDir := saveFixtureWorkspace(t, ctx, "billing",
		&resources.ModuleInterface{
			Endpoints: []*resources.InterfaceEndpoint{
				{Service: "api", Endpoint: "http", Visibility: resources.VisibilityPublic},
			},
		},
		&resources.Service{
			Name:    "api",
			Version: "0.0.1",
			Endpoints: []*resources.Endpoint{
				{Name: "http", API: "http", Visibility: resources.VisibilityPublic, Exposure: resources.ExposureNone},
			},
		},
	)
	serviceDir := filepath.Join(moduleDir, "services", "api")
	if err := os.MkdirAll(filepath.Join(serviceDir, filepath.Dir(standards.OpenAPIPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	document := `{"swagger":"2.0","info":{"title":"billing backend","version":"0.0.1"},"paths":{"/v1/billing/pages":{"get":{"x-codefly-authority-policy":{"any_checked_caller":true}}}}}`
	if err := os.WriteFile(filepath.Join(serviceDir, standards.OpenAPIPath), []byte(document), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `schema: codefly/module-package/v1
kind: module-package
id: codefly/billing
version: 0.1.0
minimum-codefly-version: ">=0.0.0"
artifact-roots:
  - services
contracts:
  composition: ">=1.0.0 <2.0.0"
services:
  - name: api
    endpoints: [http]
`
	manifestPath := filepath.Join(moduleDir, composition.PackageManifestFileName)
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	previous := filepath.Join(moduleDir, "contracts", "api", "api", "http", "openapi.json")
	if err := os.MkdirAll(filepath.Dir(previous), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(previous, []byte("previously published"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	resetContractsFlags(t)
	_, err := captureStdout(t, func() error { return ContractsCmd.RunE(ContractsCmd, []string{"billing"}) })
	if err == nil {
		t.Fatal("expected a refusal for a manifest without the contracts artifact root")
	}
	if !errors.Is(err, composition.ErrContract) {
		t.Fatalf("error %v does not wrap composition.ErrContract", err)
	}
	for _, want := range []string{manifestPath, `artifact root "contracts"`, "contracts/api/api/http/openapi.json"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if got, readErr := os.ReadFile(manifestPath); readErr != nil || string(got) != manifest {
		t.Errorf("manifest changed by a refused run (err=%v):\n%s", readErr, got)
	}
	if got, readErr := os.ReadFile(previous); readErr != nil || string(got) != "previously published" {
		t.Fatalf("refused generation changed the live endpoint: %q, %v", got, readErr)
	}

}

// The tests below scaffold a real go-grpc service and run buf inside the
// proto companion, so they need Docker and network access. Gated like the
// other agent-backed qualification tests (docs/supported-matrix.md).

func TestGenerateContractsSkipsRestWithoutOpenAPI(t *testing.T) {
	ctx := context.Background()
	root, _ := saveFixtureWorkspace(t, ctx, "billing",
		&resources.ModuleInterface{
			Endpoints: []*resources.InterfaceEndpoint{
				{Service: "api", Endpoint: "rest", Visibility: resources.VisibilityPublic},
			},
		},
		&resources.Service{
			Name:    "api",
			Version: "0.0.1",
			Endpoints: []*resources.Endpoint{
				{Name: "rest", API: "rest", Visibility: resources.VisibilityPublic, Exposure: resources.ExposureNone},
			},
		},
	)

	t.Chdir(root)
	resetContractsFlags(t)
	contractsFormat = "json"

	out, err := captureStdout(t, func() error {
		return ContractsCmd.RunE(ContractsCmd, []string{"billing"})
	})
	if err != nil {
		t.Fatalf("RunE: %v\noutput:\n%s", err, out)
	}
	if !strings.Contains(out, "api rest) has no OpenAPI document; exported for reachability only, skipped") {
		t.Fatalf("output missing rest skip notice:\n%s", out)
	}

	var catalog composition.APIContractCatalog
	decoder := json.NewDecoder(strings.NewReader(out[strings.Index(out, "{"):]))
	if err := decoder.Decode(&catalog); err != nil {
		t.Fatalf("cannot parse catalog JSON: %v\noutput:\n%s", err, out)
	}
	if len(catalog.Endpoints) != 0 {
		t.Fatalf("catalog.Endpoints = %+v, want none", catalog.Endpoints)
	}
}

// A solution backend serves plain HTTP and publishes its routes, each with its
// x-codefly-authority-policy, in the OpenAPI document its service carries. That
// document is the http endpoint's contract, exported as a rest endpoint's is,
// so the package names it and the solution's route policy rows are derived
// from it the same way: "<VERB> <path>" as served, with the declared policy.
// No agent is loaded, since an http endpoint reports no API details at Load.
func TestGenerateContractsPublishesAnHTTPEndpointsOpenAPIDocument(t *testing.T) {
	ctx := context.Background()
	root, moduleDir := saveFixtureWorkspace(t, ctx, "billing",
		&resources.ModuleInterface{
			Endpoints: []*resources.InterfaceEndpoint{
				{Service: "api", Endpoint: "http", Visibility: resources.VisibilityPublic},
			},
		},
		&resources.Service{
			Name:    "api",
			Version: "0.0.1",
			Endpoints: []*resources.Endpoint{
				{Name: "http", API: "http", Visibility: resources.VisibilityPublic, Exposure: resources.ExposureNone},
			},
		},
	)
	document := `{"swagger":"2.0","info":{"title":"billing backend","version":"0.0.1"},"paths":{
		"/v1/billing/upload-access":{"get":{"x-codefly-authority-policy":{"requires":[{"resource_kind":"billing.page","actions":["read"]}]}}},
		"/v1/billing/modules/sidekick/{path=**}":{"post":{"x-codefly-authority-policy":{"any_checked_caller":true}}}}}`
	serviceDir := filepath.Join(moduleDir, "services", "api")
	if err := os.MkdirAll(filepath.Join(serviceDir, filepath.Dir(standards.OpenAPIPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serviceDir, standards.OpenAPIPath), []byte(document), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `schema: codefly/module-package/v1
kind: module-package
id: codefly/billing
version: 0.1.0
minimum-codefly-version: ">=0.0.0"
artifact-roots:
  - contracts
  - services
contracts:
  composition: ">=1.0.0 <2.0.0"
services:
  - name: api
    endpoints: [http]
`
	if err := os.WriteFile(filepath.Join(moduleDir, composition.PackageManifestFileName), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)
	resetContractsFlags(t)
	if out, err := captureStdout(t, func() error { return ContractsCmd.RunE(ContractsCmd, []string{"billing"}) }); err != nil {
		t.Fatalf("RunE: %v\noutput:\n%s", err, out)
	}

	catalog, err := composition.LoadAPIContractCatalog(moduleDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Endpoints) != 1 {
		t.Fatalf("catalog.Endpoints = %+v, want the http endpoint", catalog.Endpoints)
	}
	entry := catalog.Endpoints[0]
	if entry.API != standards.HTTP || entry.Kind != composition.APIContractKindOpenAPI || entry.Package != "billing backend" ||
		entry.Path != "contracts/api/api/http/openapi.json" || entry.Digest != composition.APIContractDigest([]byte(document)) || len(entry.Routes) != 2 {
		t.Fatalf("catalog entry = %+v", entry)
	}

	methods, ok, err := gitops.MethodPolicies(moduleDir)
	if err != nil || !ok {
		t.Fatalf("MethodPolicies: ok=%v err=%v", ok, err)
	}
	got := map[string]string{}
	for _, m := range methods {
		got[m.GetMethod()] = fmt.Sprintf("any=%v requires=%v", m.GetAnyCheckedCaller(), m.GetRequires())
	}
	want := map[string]string{
		"GET /v1/billing/upload-access":               `any=false requires=[resource_kind:"billing.page" actions:"read"]`,
		"POST /v1/billing/modules/sidekick/{path=**}": `any=true requires=[]`,
	}
	if len(got) != len(want) {
		t.Fatalf("route rows = %v, want %v", got, want)
	}
	for method, policy := range want {
		if strings.Join(strings.Fields(got[method]), " ") != policy {
			t.Fatalf("row %s = %q, want %q (all rows %v)", method, got[method], policy, got)
		}
	}
	// Retiring the last route must replace its old policy with a digest-bound
	// document, including on the next --check.
	empty := []byte(`{"swagger":"2.0","info":{"title":"billing backend","version":"0.0.1"},"paths":{}}`)
	if err := os.WriteFile(filepath.Join(serviceDir, standards.OpenAPIPath), empty, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, check := range []bool{false, true} {
		contractsCheck = check
		if out, err := captureStdout(t, func() error { return ContractsCmd.RunE(ContractsCmd, []string{"billing"}) }); err != nil {
			t.Fatalf("route-free generation (check=%v): %v %s", check, err, out)
		}
	}
	catalog, err = composition.LoadAPIContractCatalog(moduleDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Endpoints) != 1 || len(catalog.Endpoints[0].Routes) != 0 || catalog.Endpoints[0].Digest != composition.APIContractDigest(empty) {
		t.Fatalf("route-free catalog: %+v", catalog.Endpoints)
	}
	methods, ok, err = gitops.MethodPolicies(moduleDir)
	if err != nil || !ok || len(methods) != 0 {
		t.Fatalf("route-free policies: %v ok=%v err=%v", methods, ok, err)
	}
	contractsCheck = false
	const prefix = `{"swagger":"2.0","info":{"title":"billing backend","version":"0.0.1"}`
	const get = `{"/example":{"get":{}}}`
	for _, tail := range []string{
		`}`, `,"paths":null}`, `,"paths":[]}`, `,"paths":{`,
		`,"paths":{},"paths":` + get + `}`, `,"paths":` + get + `,"paths":{}}`,
		`,"paths":{},"Paths":` + get + `}`, `,"Paths":` + get + `,"paths":{}}`,
		`,"Paths":{},"paths":` + get + `}`, `,"paths":` + get + `,"Paths":{}}`,
	} {
		if err := os.WriteFile(filepath.Join(serviceDir, standards.OpenAPIPath), []byte(prefix+tail), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := captureStdout(t, func() error { return ContractsCmd.RunE(ContractsCmd, []string{"billing"}) }); err == nil {
			t.Fatalf("generation accepted %s", tail)
		}
		published, err := os.ReadFile(filepath.Join(moduleDir, catalog.Endpoints[0].Path))
		if err != nil || string(published) != string(empty) {
			t.Fatalf("failed generation replaced the published document: %v", err)
		}
	}
}

// The tests below scaffold a real go-grpc service and run buf inside the
// proto companion, so they need Docker and network access. Gated like the
// other agent-backed qualification tests (docs/supported-matrix.md).

func buildCodeflyBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "codefly")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/codefly-dev/cli/cmd/codefly")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build codefly binary: %v\n%s", err, out)
	}
	return bin
}

func runCodefly(t *testing.T, bin, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("codefly %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

// scaffoldGoGRPCFixture builds a workspace with a go-grpc "api" service in
// module "billing", exposes its "grpc" endpoint through the module interface,
// and gives the module a minimal package manifest. It returns the module
// directory.
func scaffoldGoGRPCFixture(t *testing.T) string {
	t.Helper()
	// The in-process agent instance cache is keyed only by module/service name
	// (core's services.Load), so a prior test's "billing/api" fixture — a
	// different temp workspace, since deleted — would otherwise be served here.
	services.ClearAgents()
	ctx := context.Background()
	bin := buildCodeflyBinary(t)

	root := t.TempDir()
	runCodefly(t, bin, root, "init", "workspace", "qualify-ws", "--default", "--layout", "modules")
	wsDir := filepath.Join(root, "qualify-ws")
	runCodefly(t, bin, wsDir, "add", "module", "billing", "--yes")
	moduleDir := filepath.Join(wsDir, "modules", "billing")
	runCodefly(t, bin, moduleDir, "add", "service", "api", "--agent", "go-grpc", "--default")

	service, err := resources.LoadServiceFromDir(ctx, filepath.Join(moduleDir, "services", "api"))
	if err != nil {
		t.Fatalf("LoadServiceFromDir: %v", err)
	}
	found := false
	for _, endpoint := range service.Endpoints {
		if endpoint.Name == "grpc" {
			endpoint.Visibility = resources.VisibilityPublic
			// A public endpoint states its exposure (core v0.14.0).
			endpoint.Exposure = resources.ExposureNone
			found = true
		}
	}
	if !found {
		t.Fatalf("go-grpc scaffold has no grpc endpoint: %+v", service.Endpoints)
	}
	if err := service.SaveAtDir(ctx, service.Dir()); err != nil {
		t.Fatalf("save service: %v", err)
	}

	module, err := resources.LoadModuleFromDir(ctx, moduleDir)
	if err != nil {
		t.Fatalf("LoadModuleFromDir: %v", err)
	}
	module.Interface = &resources.ModuleInterface{
		Endpoints: []*resources.InterfaceEndpoint{
			{Service: "api", Endpoint: "grpc", Visibility: resources.VisibilityPublic},
		},
	}
	if err := module.Save(ctx); err != nil {
		t.Fatalf("save module: %v", err)
	}

	manifest := `kind: module-package
schema: codefly/module-package/v1
id: codefly/billing
version: 0.1.0
minimum-codefly-version: ">=0.0.0"
artifact-roots:
  - contracts/api
contracts:
  composition: ">=1.0"
services:
  - name: api
    endpoints:
      - grpc
      - rest
`
	if err := os.WriteFile(filepath.Join(moduleDir, "module.package.codefly.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write module.package.codefly.yaml: %v", err)
	}
	return moduleDir
}

func TestGenerateContractsGoGrpc(t *testing.T) {
	conformancetest.Gate(t, "linux-amd64-docker-generate", "docker")
	moduleDir := scaffoldGoGRPCFixture(t)

	t.Chdir(moduleDir)
	resetContractsFlags(t)
	contractsFormat = "json"

	out, err := captureStdout(t, func() error {
		return ContractsCmd.RunE(ContractsCmd, []string{"billing"})
	})
	if err != nil {
		t.Fatalf("RunE: %v\noutput:\n%s", err, out)
	}

	contractPath := filepath.Join(moduleDir, "contracts", "api", "api", "grpc", "contract.binpb")
	data, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractPath, err)
	}
	var set descriptorpb.FileDescriptorSet
	if err := googleproto.Unmarshal(data, &set); err != nil {
		t.Fatalf("contract.binpb does not parse as a FileDescriptorSet: %v", err)
	}
	hasService := false
	for _, file := range set.GetFile() {
		if len(file.GetService()) > 0 {
			hasService = true
		}
	}
	if !hasService {
		t.Fatal("descriptor set contains no service")
	}

	var catalog composition.APIContractCatalog
	decoder := json.NewDecoder(strings.NewReader(out[strings.Index(out, "{"):]))
	if err := decoder.Decode(&catalog); err != nil {
		t.Fatalf("cannot parse catalog JSON: %v\noutput:\n%s", err, out)
	}
	if len(catalog.Endpoints) != 1 || len(catalog.Endpoints[0].Services) == 0 {
		t.Fatalf("catalog.Endpoints = %+v, want one endpoint with services", catalog.Endpoints)
	}
	procedure := catalog.Endpoints[0].Services[0].Procedures[0]
	if !strings.HasPrefix(procedure, "/") {
		t.Fatalf("procedure %q does not start with /", procedure)
	}

	manifest, err := composition.LoadPackageManifest(moduleDir)
	if err != nil {
		t.Fatalf("LoadPackageManifest: %v", err)
	}
	var apiContracts []composition.ProvidedAPIContract
	for _, service := range manifest.Services {
		if service.Name == "api" {
			apiContracts = service.APIContracts
		}
	}
	if len(apiContracts) != 1 {
		t.Fatalf("api service api-contracts = %+v, want exactly one", apiContracts)
	}
	if want := composition.APIContractDigest(data); apiContracts[0].Digest != want {
		t.Fatalf("manifest digest = %s, want %s", apiContracts[0].Digest, want)
	}
}

func TestGenerateContractsCheckDetectsDrift(t *testing.T) {
	conformancetest.Gate(t, "linux-amd64-docker-generate", "docker")
	moduleDir := scaffoldGoGRPCFixture(t)

	t.Chdir(moduleDir)
	resetContractsFlags(t)
	if err := ContractsCmd.RunE(ContractsCmd, []string{"billing"}); err != nil {
		t.Fatalf("initial generate: %v", err)
	}

	resetContractsFlags(t)
	contractsCheck = true
	if err := ContractsCmd.RunE(ContractsCmd, []string{"billing"}); err != nil {
		t.Fatalf("--check on freshly generated contracts should exit 0: %v", err)
	}

	contractPath := filepath.Join(moduleDir, "contracts", "api", "api", "grpc", "contract.binpb")
	original, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := append([]byte(nil), original...)
	corrupted[0] ^= 0xFF
	if err := os.WriteFile(contractPath, corrupted, 0o644); err != nil {
		t.Fatal(err)
	}

	resetContractsFlags(t)
	contractsCheck = true
	out, err := captureStdout(t, func() error {
		return ContractsCmd.RunE(ContractsCmd, []string{"billing"})
	})
	if err == nil {
		t.Fatalf("--check on drifted contracts should fail\noutput:\n%s", out)
	}
	if !strings.Contains(out, "api/grpc/contract.binpb") {
		t.Fatalf("drift output does not name the differing path:\n%s", out)
	}

	if err := os.WriteFile(contractPath, original, 0o644); err != nil {
		t.Fatal(err)
	}
	resetContractsFlags(t)
	contractsCheck = true
	if err := ContractsCmd.RunE(ContractsCmd, []string{"billing"}); err != nil {
		t.Fatalf("--check after restoring the contract should exit 0: %v", err)
	}
}

func TestEndpointCarriesContract(t *testing.T) {
	for _, api := range []string{standards.GRPC, standards.CONNECT, standards.REST, standards.HTTP} {
		if !endpointCarriesContract(api) {
			t.Errorf("endpointCarriesContract(%q) = false, want true", api)
		}
	}
	for _, api := range []string{standards.TCP, standards.MCP} {
		if endpointCarriesContract(api) {
			t.Errorf("endpointCarriesContract(%q) = true, want false", api)
		}
	}
}

func TestServiceContractPackage(t *testing.T) {
	// protoDir holds the service's own files; imports buf pulls in live
	// elsewhere and must be ignored even when they declare services.
	protoDir := t.TempDir()
	// witness.proto stands for a client facade the service generates stubs from
	// but does not serve. A subtest only sees it when its own descriptor set
	// names it, so its presence here changes nothing for the others.
	for _, rel := range []string{
		"saas/acct/v1/api.proto",
		"saas/shared/v1/types.proto",
		"saas/policylog/v1/witness.proto",
	} {
		full := filepath.Join(protoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("syntax = \"proto3\";\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	file := func(name, pkg string, withService bool) *descriptorpb.FileDescriptorProto {
		f := &descriptorpb.FileDescriptorProto{Name: googleproto.String(name), Package: googleproto.String(pkg)}
		if withService {
			f.Service = []*descriptorpb.ServiceDescriptorProto{{Name: googleproto.String("Svc")}}
		}
		return f
	}

	t.Run("single service package, ignoring message-only packages and imports", func(t *testing.T) {
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("saas/acct/v1/api.proto", "saas.acct.v1", true),
			file("saas/shared/v1/types.proto", "saas.shared.v1", false),
			// an import: has a service but is not one of the service's own files.
			file("google/protobuf/descriptor.proto", "google.protobuf", true),
		}}
		pkg, err := serviceContractPackage(set, protoDir, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pkg != "saas.acct.v1" {
			t.Fatalf("pkg = %q, want saas.acct.v1", pkg)
		}
	})

	t.Run("no own file declares a service is an error", func(t *testing.T) {
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("saas/acct/v1/api.proto", "saas.acct.v1", false),
			file("saas/shared/v1/types.proto", "saas.shared.v1", false),
		}}
		if _, err := serviceContractPackage(set, protoDir, nil); err == nil {
			t.Fatal("expected an error when no own file declares a service")
		}
	})

	t.Run("services across multiple own packages is an error", func(t *testing.T) {
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("saas/acct/v1/api.proto", "saas.acct.v1", true),
			file("saas/shared/v1/types.proto", "saas.shared.v1", true),
		}}
		if _, err := serviceContractPackage(set, protoDir, nil); err == nil {
			t.Fatal("expected an error when services span multiple packages")
		}
	})

	t.Run("a declared surface scopes the package, so a client facade in a foreign package is not a second contract package", func(t *testing.T) {
		// The shape that sent this to a CLI issue: a service whose own tree
		// carries BOTH its served API and a client facade for another
		// service's API. The facade has to sit in the owned tree for codegen to
		// reach it, and it declares a service in its own package, so the
		// unscoped rule reports a multi-package endpoint for a contract that is
		// in fact single-package. The declared surface already says which
		// services the endpoint serves.
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("saas/acct/v1/api.proto", "saas.acct.v1", true),
			file("saas/policylog/v1/witness.proto", "saas.policylog.v1", true),
		}}
		surface := []composition.APIContractService{
			{Name: "AcctService", FullName: "saas.acct.v1.AcctService"},
		}
		pkg, err := serviceContractPackage(set, protoDir, surface)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pkg != "saas.acct.v1" {
			t.Fatalf("pkg = %q, want saas.acct.v1", pkg)
		}
		// Without the surface the same set is still refused, so the rule is
		// scoped by a declaration rather than removed.
		if _, err = serviceContractPackage(set, protoDir, nil); err == nil {
			t.Fatal("expected the unscoped call to still refuse two service packages")
		}
	})

	t.Run("a surface naming no declared package is refused by name", func(t *testing.T) {
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("saas/acct/v1/api.proto", "saas.acct.v1", true),
			file("saas/shared/v1/types.proto", "saas.shared.v1", true),
		}}
		surface := []composition.APIContractService{
			{Name: "Absent", FullName: "saas.absent.v1.Absent"},
		}
		if _, err := serviceContractPackage(set, protoDir, surface); err == nil || !strings.Contains(err.Error(), "saas.absent.v1") {
			t.Fatalf("expected the absent inventory package to be named: %v", err)
		}
	})

	t.Run("a listener may exclusively implement an imported package", func(t *testing.T) {
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("saas/acct/v1/api.proto", "saas.acct.v1", false),
			file("host/authority/v1/api.proto", "host.authority.v1", true),
		}}
		pkg, err := serviceContractPackage(set, protoDir, []composition.APIContractService{{Name: "Svc", FullName: "host.authority.v1.Svc"}})
		if err != nil || pkg != "host.authority.v1" {
			t.Fatalf("imported interface package: %q, %v", pkg, err)
		}
	})

	t.Run("a surface whose service name carries no package qualifier narrows nothing", func(t *testing.T) {
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("saas/acct/v1/api.proto", "saas.acct.v1", true),
		}}
		surface := []composition.APIContractService{{Name: "Acct", FullName: "Acct"}}
		pkg, err := serviceContractPackage(set, protoDir, surface)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pkg != "saas.acct.v1" {
			t.Fatalf("pkg = %q, want saas.acct.v1", pkg)
		}
	})

	t.Run("descriptor names not matching own paths reports a layout remap, not 'no services'", func(t *testing.T) {
		// buf stripped a "saas/" prefix (a module path or roots entry), so no
		// descriptor file name equals its path under protoDir even though the
		// service does declare one.
		set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
			file("acct/v1/api.proto", "saas.acct.v1", true),
			file("shared/v1/types.proto", "saas.shared.v1", false),
		}}
		_, err := serviceContractPackage(set, protoDir, nil)
		if err == nil {
			t.Fatal("expected an error when no descriptor file matches an own path")
		}
		if !strings.Contains(err.Error(), "remapping file names") {
			t.Fatalf("error = %v, want it to name the file-name remap cause", err)
		}
	})
}

// A route's path is the full path; the group's path is never prepended to it.
func TestContractRoutesAreNotDoubledByTheirGroupPath(t *testing.T) {
	routes := contractRoutes([]*basev1.RestRouteGroup{{Path: "/v1/sidekick/chat/bounded", Routes: []*basev1.RestRoute{
		{Path: "/v1/sidekick/chat/bounded/cancel", Method: basev1.HTTPMethod_POST},
		{Path: "/v1/sidekick/chat/bounded/facets", Method: basev1.HTTPMethod_GET},
	}}})
	if len(routes) != 2 || routes[0].Path != "/v1/sidekick/chat/bounded/cancel" || routes[0].Method != "POST" || routes[1].Path != "/v1/sidekick/chat/bounded/facets" {
		t.Fatalf("routes: %+v", routes)
	}
}
