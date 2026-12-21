package solutionshape

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/composition"
)

// conformingSolution writes the shape `codefly add solution` generates, so a
// test that breaks one rule changes exactly that rule.
func conformingSolution(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "module.codefly.yaml"), `kind: module
name: quill
service-entry: backend
services:
    - name: backend
    - name: web
interface:
    endpoints:
        - service: backend
          endpoint: http
          visibility: public
        - service: web
          endpoint: http
          visibility: internal
`)
	write(t, filepath.Join(dir, "solution.codefly.yaml"), `schema_version: codefly.solution-manifest/v1
protocol_version: codefly.solution/v1
api:
    exposes:
        - id: http
          protocol: http
    consumes:
        - id: documents
          protocol: connect
          module: documents
          service: documents
          endpoint: grpc
          as: documents
lifecycle:
    package: true
    render: true
`)
	write(t, filepath.Join(dir, "module.contract.codefly.yaml"), `schema: codefly/module-contract/v1
principal: quill
owner_aware: true
namespaces: []
queues: []
scope_ceilings:
    - resource_kind: quill.page
      actions: [read, write]
roles:
    - name: admin
      scopes:
        - resource_kind: quill.page
          actions: [read, write]
    - name: user
      scopes:
        - resource_kind: quill.page
          actions: [read, write]
bindings: []
`)
	// The published contract the package carries. The manifest loader checks
	// every artifact root exists on disk, and the authority derives each
	// route's method policy from this document — so the routes carry the
	// policies the contract's one role grants, and the package names the
	// document's real digest, which is what the policy reader holds it to.
	writePackagedRoutes(t, dir, conformingRoutes)
	conformingServices(t, dir)
	return dir
}

// conformingRoutes is the scaffold's published routes: one route per action its
// role grants, and one relayed module route that admits any checked caller, as
// a solution's relays do.
const conformingRoutes = `{"swagger":"2.0","basePath":"/",` +
	`"info":{"title":"quill solution backend","version":"0.0.1"},"paths":{` +
	`"/v1/quill/pages":{` +
	`"get":{"x-codefly-authority-policy":{"requires":[{"resource_kind":"quill.page","actions":["read"]}]}},` +
	`"post":{"x-codefly-authority-policy":{"requires":[{"resource_kind":"quill.page","actions":["write"]}]}}},` +
	`"/v1/quill/modules/documents/{path=**}":{"post":{"x-codefly-authority-policy":{"any_checked_caller":true}}}}}`

// writePackagedRoutes writes the published OpenAPI document and the package
// manifest that names it, with the digest the policy reader checks. A test
// that changes the routes calls it again.
func writePackagedRoutes(t *testing.T, dir, routes string) {
	t.Helper()
	write(t, filepath.Join(dir, "contracts", "api", "backend", "http", "openapi.json"), routes)
	sum := sha256.Sum256([]byte(routes))
	write(t, filepath.Join(dir, "module.package.codefly.yaml"), `kind: module-package
schema: codefly/module-package/v1
id: northwind/quill
version: 0.1.0
minimum-codefly-version: ">=0.1.220 <1.0.0"
artifact-roots:
    - contracts
    - services
services:
    - name: backend
      endpoints: [http]
      api-contracts:
        - endpoint: http
          kind: openapi
          package: quill solution backend
          path: contracts/api/backend/http/openapi.json
          digest: sha256:`+hex.EncodeToString(sum[:])+`
contracts:
    composition: ">=1.0.0 <2.0.0"
`)
}

// conformingServices writes the two services the shape names.
func conformingServices(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, "services", "backend", "service.codefly.yaml"), `kind: service
name: backend
version: 0.0.0
agent:
    publisher: codefly.dev
    kind: codefly:service
    name: go
    version: 0.0.70
module-identity: true
service-dependencies:
    - interface: codefly.dev/authority@>=0.2.0 <0.4.0
    - name: hop
      module: authority
      kind: external
      endpoints:
        - name: grpc
endpoints:
    - name: http
      visibility: public
      exposure: none
      api: http
`)
	write(t, filepath.Join(dir, "services", "backend", FrontendFileName), `title: Quill
order: 60
exposed_module: ./Page
host_contract: 1
`)
	write(t, filepath.Join(dir, "services", "web", "service.codefly.yaml"), `name: web
version: 0.0.0
agent:
    publisher: codefly.dev
    kind: codefly:service
    name: nextjs
    version: 0.0.167
endpoints:
    - name: http
      visibility: public
      exposure: none
`)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func checkFor(t *testing.T, report *Report, code string) Check {
	t.Helper()
	for _, check := range report.Checks {
		if check.Code == code {
			return check
		}
	}
	t.Fatalf("no check %q in report: %+v", code, report.Checks)
	return Check{}
}

// The shape the CLI generates must be the shape the CLI accepts. If these ever
// disagree, one of them is wrong and a scaffolded solution is born failing.
func TestTheGeneratedShapeConforms(t *testing.T) {
	report := Inspect("quill", conformingSolution(t))
	if !report.IsSolution {
		t.Fatal("a module shipping a solution manifest was not read as a solution")
	}
	if !report.Conforms() {
		for _, check := range report.Checks {
			if check.Status != StatusOK {
				t.Errorf("%s: %s — %s", check.Status, check.Code, check.Message)
			}
		}
		t.Fatal("the shape the scaffold generates does not pass the check")
	}
}

// A plain module is not a broken solution. This command is run across a whole
// tree, and reporting every library as a failing solution would make it useless.
func TestAModuleWithNoManifestIsNotASolution(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "module.codefly.yaml"), "kind: module\nname: plain\nservices: []\n")
	report := Inspect("plain", dir)
	if report.IsSolution {
		t.Fatal("a module with no solution manifest was read as a solution")
	}
	if !report.Conforms() {
		t.Fatal("a plain module was reported as a failing solution")
	}
}

// The rule that fails silently in production, which is why this checker exists.
func TestOwnerAwareMissingFails(t *testing.T) {
	dir := conformingSolution(t)
	write(t, filepath.Join(dir, "module.contract.codefly.yaml"), `schema: codefly/module-contract/v1
principal: quill
namespaces: []
queues: []
scope_ceilings: []
bindings: []
`)
	report := Inspect("quill", dir)
	check := checkFor(t, report, CodeOwnerAwareMissing)
	if check.Status != StatusFail {
		t.Fatalf("owner_aware missing was %s, want fail", check.Status)
	}
	if report.Conforms() {
		t.Fatal("a solution that can act for nobody was reported as conforming")
	}
}

// The mesh rule: an edge to a module is a path past the authority's check.
func TestADirectModuleEdgeFails(t *testing.T) {
	dir := conformingSolution(t)
	write(t, filepath.Join(dir, "services", "backend", "service.codefly.yaml"), `kind: service
name: backend
version: 0.0.0
agent:
    publisher: codefly.dev
    kind: codefly:service
    name: go
    version: 0.0.70
module-identity: true
service-dependencies:
    - interface: codefly.dev/authority@>=0.2.0 <0.4.0
    - name: documents
      module: documents
      endpoints:
        - name: grpc
endpoints:
    - name: http
      visibility: public
      exposure: none
      api: http
`)
	report := Inspect("quill", dir)
	check := checkFor(t, report, CodeModuleEdgeDeclared)
	if check.Status != StatusFail {
		t.Fatalf("a direct module edge was %s, want fail", check.Status)
	}
	// The authority's own door is not an offence.
	if got := check.Message; got == "" {
		t.Fatal("the failure does not name the edge")
	}
}

// service-entry is load-bearing: a run resolves the solution manifest only
// through it, so a wrong one leaves every consumed route unrouted, silently.
func TestAWrongServiceEntryFails(t *testing.T) {
	dir := conformingSolution(t)
	write(t, filepath.Join(dir, "module.codefly.yaml"), `kind: module
name: quill
service-entry: web
services:
    - name: backend
    - name: web
`)
	report := Inspect("quill", dir)
	if checkFor(t, report, CodeServiceEntryNotTheEntry).Status != StatusFail {
		t.Fatal("a service-entry naming the shell was accepted")
	}
}

// Without the package the render declares no presence, so nobody can install
// the solution and the contract's scopes reach no host.
func TestAMissingPackageFails(t *testing.T) {
	dir := conformingSolution(t)
	if err := os.Remove(filepath.Join(dir, "module.package.codefly.yaml")); err != nil {
		t.Fatal(err)
	}
	report := Inspect("quill", dir)
	if checkFor(t, report, CodePackageMissing).Status != StatusFail {
		t.Fatal("a solution with no published identity was accepted")
	}
}

// Publishing the shell is wrong but not broken: a host that federates the
// remote simply does not need it. That is a warning, not a failure.
func TestPublishingTheShellWarnsRatherThanFails(t *testing.T) {
	dir := conformingSolution(t)
	path := filepath.Join(dir, "module.package.codefly.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, strings.Replace(string(data), "\ncontracts:", "\n    - name: web\n      endpoints: [http]\ncontracts:", 1))
	report := Inspect("quill", dir)
	if checkFor(t, report, CodePackagePublishesShell).Status != StatusWarn {
		t.Fatal("publishing the shell should warn, not fail")
	}
	if !report.Conforms() {
		t.Fatal("a warning was treated as a failure")
	}
}

// A consumed entry with no route name is unroutable, and core's own schema
// lets it default — so nothing else catches it.
func TestAConsumedAPIWithNoRouteNameFails(t *testing.T) {
	dir := conformingSolution(t)
	write(t, filepath.Join(dir, "solution.codefly.yaml"), `schema_version: codefly.solution-manifest/v1
protocol_version: codefly.solution/v1
api:
    exposes:
        - id: http
          protocol: http
    consumes:
        - id: documents
          protocol: connect
          module: documents
          service: documents
          endpoint: grpc
lifecycle:
    package: true
    render: true
`)
	report := Inspect("quill", dir)
	if checkFor(t, report, CodeConsumedAPIUnnamed).Status != StatusFail {
		t.Fatal("a consumed API with no route name was accepted")
	}
}

// The backend must present the solution's identity, or the authority refuses
// the whole authority request.
func TestAMissingModuleIdentityFails(t *testing.T) {
	dir := conformingSolution(t)
	write(t, filepath.Join(dir, "services", "backend", "service.codefly.yaml"), `kind: service
name: backend
version: 0.0.0
agent:
    publisher: codefly.dev
    kind: codefly:service
    name: go
    version: 0.0.70
endpoints:
    - name: http
      visibility: public
      exposure: none
      api: http
`)
	report := Inspect("quill", dir)
	if checkFor(t, report, CodeModuleIdentityMissing).Status != StatusFail {
		t.Fatal("a backend that presents no identity was accepted")
	}
}

// A consumed module with no binding is reported, but as a warning: it is
// correct when the module is reached with the viewer's own credential, which
// is what quill does for sidekick, tracing and annotations. Failing it would fail
// the reference solution.
func TestAConsumedModuleWithNoBindingWarnsRatherThanFails(t *testing.T) {
	report := Inspect("quill", conformingSolution(t))
	check := checkFor(t, report, CodeConsumedWithoutBinding)
	if check.Status != StatusWarn {
		t.Fatalf("a consumed module with no binding was %s, want warn", check.Status)
	}
	if !strings.Contains(check.Message, "documents") {
		t.Fatalf("the warning does not name the module: %q", check.Message)
	}
	if !report.Conforms() {
		t.Fatal("a warning was treated as a failure")
	}
}

// A shell declared with no app behind it is the state conforming the fleet
// created: the manifest was added, the page was never written. It warns rather
// than fails — the solution is correctly shaped and nothing breaks until
// someone runs the shell — but it is reported, because a declared service with
// no source is invisible to every other reading.
func TestAPageShellWithNoAppWarns(t *testing.T) {
	dir := conformingSolution(t)
	report := Inspect("quill", dir)
	if checkFor(t, report, CodePageShellHasNoApp).Status != StatusWarn {
		t.Fatal("a shell with no app behind it was not reported")
	}
	if !report.Conforms() {
		t.Fatal("a warning was treated as a failure")
	}

	// With an app where the manifest says it is, the finding goes away.
	write(t, filepath.Join(dir, "services", PageService, "code", "package.json"), `{"name":"web","private":true}`)
	if checkFor(t, Inspect("quill", dir), CodePageShellHasNoApp).Status != StatusOK {
		t.Fatal("a shell with a real app was still reported")
	}
}

// TestAPageShellFindsItsAppWhereTheManifestSaysItIs covers the two layouts in
// use. They differ by exactly `spec.source-dir`, and a check that knew only
// one reported the other as having no app: a shell this CLI scaffolds takes
// the nextjs agent's default and gets its app under `code/`, while the
// fleet's hand-written pages sit at the service root and say `source-dir: .`.
// The first `codefly add solution` ever run reported its own freshly
// scaffolded, working shell as empty.
func TestAPageShellFindsItsAppWhereTheManifestSaysItIs(t *testing.T) {
	for _, layout := range []struct {
		name string
		// sourceDir is written into spec; empty means the key is absent, so
		// the agent's own default applies.
		sourceDir string
		appDir    string
	}{
		{"the agent's default puts the app under code/", "", "code"},
		{"source-dir . puts the app at the service root", ".", ""},
	} {
		t.Run(layout.name, func(t *testing.T) {
			dir := conformingSolution(t)
			shell := filepath.Join(dir, "services", PageService)
			if layout.sourceDir != "" {
				manifest := filepath.Join(shell, "service.codefly.yaml")
				existing, err := os.ReadFile(manifest)
				if err != nil {
					t.Fatalf("cannot read the shell's manifest: %v", err)
				}
				write(t, manifest, string(existing)+"spec:\n    source-dir: "+layout.sourceDir+"\n")
			}
			write(t, filepath.Join(shell, layout.appDir, "package.json"), `{"name":"web","private":true}`)
			if checkFor(t, Inspect("quill", dir), CodePageShellHasNoApp).Status != StatusOK {
				t.Fatal("the shell's app was not found where the manifest says it is")
			}
		})
	}
}

// TestAPackageCarryingNoBackendContractFails. The authority derives the
// method policy of every route from the contract the package carries, so a
// package declaring none is delivered the module's ceilings and no policy —
// "no delivered method policies; declared ceilings alone do not admit a
// call". The backend boots, serves its route, declares its policy, and admits
// nothing; the only sign is a warning in the authority's log during a run.
//
// Of the nine solutions in one fleet, the two that are actually run — quill
// and proposals — carry it and the other seven do not.
func TestAPackageCarryingNoBackendContractFails(t *testing.T) {
	dir := conformingSolution(t)
	if checkFor(t, Inspect("quill", dir), CodeBackendContractMissing).Status != StatusOK {
		t.Fatal("a package carrying the backend's contract was reported")
	}

	write(t, filepath.Join(dir, "module.package.codefly.yaml"), `kind: module-package
schema: codefly/module-package/v1
id: northwind/quill
version: 0.1.0
minimum-codefly-version: ">=0.1.220 <1.0.0"
artifact-roots:
    - services
services:
    - name: backend
      endpoints: [http]
contracts:
    composition: ">=1.0.0 <2.0.0"
`)
	report := Inspect("quill", dir)
	if checkFor(t, report, CodeBackendContractMissing).Status != StatusFail {
		t.Fatal("a package carrying no contract for the backend was not reported")
	}
	if report.Conforms() {
		t.Fatal("a solution that can admit no call to any route it serves was called conformant")
	}
}

// The package that publishes no contract at all is already failed by
// checkBackendContract, with the remediation. Saying it a second time in
// another vocabulary helps nobody.
func TestNoPublishedContractIsNotReportedTwice(t *testing.T) {
	dir := conformingSolution(t)
	write(t, filepath.Join(dir, "module.package.codefly.yaml"), `kind: module-package
schema: codefly/module-package/v1
id: northwind/quill
version: 0.1.0
minimum-codefly-version: ">=0.1.220 <1.0.0"
artifact-roots:
    - contracts
    - services
services:
    - name: backend
      endpoints: [http]
contracts:
    composition: ">=1.0.0 <2.0.0"
`)
	report := Inspect("quill", dir)
	if checkFor(t, report, CodeBackendContractMissing).Status != StatusFail {
		t.Fatal("a package carrying no contract was accepted")
	}
}

func TestModuleEdgeFollowsRuntimeReach(t *testing.T) {
	for _, kind := range []string{"external", "schema", "build", "completion", "runtime", "unknown"} {
		t.Run(kind, func(t *testing.T) {
			dir := conformingSolution(t)
			path := filepath.Join(dir, "services", "backend", "service.codefly.yaml")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			source := strings.Replace(string(data), "name: hop", "name: local", 1)
			write(t, path, strings.Replace(source, "kind: external", "kind: "+kind, 1))
			want := StatusOK
			if kind == "runtime" || kind == "unknown" {
				want = StatusFail
			}
			if got := checkFor(t, Inspect("quill", dir), CodeModuleEdgeDeclared); got.Status != want {
				t.Fatalf("kind %s: got %s, want %s (%s)", kind, got.Status, want, got.Message)
			}
		})
	}
}

func TestPublishedBackendWithExplicitlyEmptyPaths(t *testing.T) {
	dir := conformingSolution(t)
	writePackagedRoutes(t, dir, `{"swagger":"2.0","info":{"title":"quill solution backend","version":"0.0.1"},"paths":{}}`)
	report := Inspect("quill", dir)
	if !report.Conforms() || checkFor(t, report, CodeBackendContractMissing).Status != StatusOK {
		t.Fatalf("route-free contract rejected: %+v", report)
	}
}

func TestDoctorVerifiesPublishedBackendBytes(t *testing.T) {
	dir := conformingSolution(t)
	path := filepath.Join(dir, "contracts", "api", "backend", "http", "openapi.json")
	const prefix = `{"swagger":"2.0","info":{"title":"quill solution backend","version":"0.0.1"}`
	const empty = prefix + `,"paths":{}}`
	writePackagedRoutes(t, dir, empty)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reject := func(reason string) {
		t.Helper()
		report := Inspect("quill", dir)
		if report.Conforms() || checkFor(t, report, CodeBackendContractMissing).Status != StatusFail {
			t.Fatalf("accepted %s", reason)
		}
	}
	reject("absent source")
	write(t, path, conformingRoutes)
	reject("changed source")
	const get = `{"/example":{"get":{}}}`
	for _, fields := range []string{
		`}`, `,"paths":null}`, `,"paths":[]}`, `,"paths":{`,
		`,"paths":{},"paths":` + get + `}`, `,"paths":` + get + `,"paths":{}}`,
		`,"paths":{},"Paths":` + get + `}`, `,"Paths":` + get + `,"paths":{}}`,
		`,"Paths":{},"paths":` + get + `}`, `,"paths":` + get + `,"Paths":{}}`,
	} {
		writePackagedRoutes(t, dir, prefix+fields)
		reject(fields)
	}
	// Even with matching digests, a nonempty document cannot back an empty inventory.
	for _, doc := range []string{empty, conformingRoutes} {
		writePackagedRoutes(t, dir, doc)
		catalog := composition.APIContractCatalog{Schema: composition.APIContractCatalogSchema, Package: "northwind/quill", Version: "0.1.0", Endpoints: []composition.APIContractEndpoint{{
			Service: "backend", Endpoint: "http", API: "http", Kind: composition.APIContractKindOpenAPI, Package: "quill solution backend",
			Path: "contracts/api/backend/http/openapi.json", Digest: composition.APIContractDigest([]byte(doc)), Routes: []composition.APIContractRoute{},
		}}}
		data, err := catalog.CanonicalBytes()
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, composition.APIContractCatalogFileName), string(data))
		if doc == empty {
			if report := Inspect("quill", dir); !report.Conforms() {
				t.Fatalf("valid empty catalog rejected: %+v", report)
			}
		} else {
			reject("populated source under empty inventory")
		}
	}
}

func TestSolutionAppsRespectModuleIdentity(t *testing.T) {
	dir := conformingSolution(t)
	path := filepath.Join(dir, "module.contract.codefly.yaml")
	contract, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(contract)+"installation_role: solution\n")
	write(t, filepath.Join(dir, "apps", "reader", "ui", "view.json"), `{"title":"List","actions":[{"operation":"item.list","label":"List"}]}`)
	for _, name := range []string{"quill", "different"} {
		write(t, filepath.Join(dir, "solution.apps.codefly.yaml"), "schema: codefly/solution-apps/v1\nsolution: "+name+"\napps:\n  reader: [item.list]\n")
		write(t, filepath.Join(dir, "apps", "reader", "app.codefly.yaml"), "kind: app\nname: reader\nsolution: "+name+"\noperations: [item.list]\nui: ./ui\n")
		report := Inspect("quill", dir)
		check := checkFor(t, report, CodeSolutionApps)
		if (name == "quill") != (check.Status == StatusOK) {
			t.Errorf("owner %q: %+v", name, check)
		}
	}
}
