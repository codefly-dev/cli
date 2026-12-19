package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	solutionhost "github.com/codefly-dev/authority/libraries/solutionhost/go"
	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/gitops/cellfile"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func cellServiceYAML(name string) string {
	return devServiceYAML(name) + `endpoints:
  - name: grpc
    api: grpc
  - name: http
    api: http
`
}

func TestCellSourceCarriesTheEnvironmentPublicationPath(t *testing.T) {
	workspace := writeCellWorkspace(t)
	runGit(t, workspace.Dir(), "init", "--initial-branch=main")
	runGit(t, workspace.Dir(), "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "source")
	for _, path := range []string{"deployments", "deployments/environments/aurora"} {
		env := &environments.Environment{Gitops: &environments.EnvironmentGitops{
			RepoURL: "https://github.com/northwind/platform-northwind.git", Branch: "main", Path: path,
		}}
		source := cellSource(context.Background(), workspace, env)
		require.NotNil(t, source)
		if path == DefaultGitopsPath {
			require.Empty(t, source.Path, "retained cell files preserve their default publication path")
		} else {
			require.Equal(t, path, source.Path, "infra must read the same root that publish writes")
		}
	}
}

// exposedCellServiceYAML is cellServiceYAML for the service whose `http`
// endpoint the staging environment routes an ingress to: it is public and
// states its exposure, or the route is refused.
func exposedCellServiceYAML(name string) string {
	return strings.Replace(cellServiceYAML(name), "    api: http\n", "    api: http\n    visibility: public\n    exposure: public\n", 1)
}

// Omit this section when the ledger is a deployed workload in the composition.
const managedLedgerFixture = `    managed-services:
      billing/ledger:
        kind: external
        external-name: ledger.example.test
        port: 5432
        egress-cidrs: [203.0.113.0/24]
`

// writeCellWorkspace lays down the cell fixture; each edit replaces one
// string of a file, keyed by the file's path, before the workspace loads.
func writeCellWorkspace(t *testing.T, edits ...[3]string) *resources.Workspace {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		resources.WorkspaceConfigurationName: `name: acme
layout: modules
modules:
  - name: shop
  - name: billing
environments:
  - name: staging
    namespace: acme
    ingress:
      - name: shop-http
        service: shop/api
        endpoint: http
        hosts: [shop.example.test]
` + managedLedgerFixture + `    egress:
      shop/api: {hosts: [identity.example.test, {name: api.github.com, port: 8443}]}
    cell:
      shop/api: {bindings: [vault, identity], cloud-identity: true, presenter: [http]}
    host:
      coordinate: region-a
      component: platform-host
      domain: acme
      audience: accounts
      trust_domain: cluster.example
      delivery: billing/ledger/http
`,
		filepath.Join("modules", "shop", resources.ModuleConfigurationName):                           "kind: module\nname: shop\nservices:\n  - name: api\n",
		filepath.Join("modules", "shop", "services", "api", resources.ServiceConfigurationName):       exposedCellServiceYAML("api"),
		filepath.Join("modules", "billing", resources.ModuleConfigurationName):                        "kind: module\nname: billing\nservices:\n  - name: ledger\n",
		filepath.Join("modules", "billing", "services", "ledger", resources.ServiceConfigurationName): cellServiceYAML("ledger") + "service-dependencies:\n  - name: api\n    module: shop\n    endpoints:\n      - name: grpc\n",
	}
	for _, edit := range edits {
		require.Contains(t, files[edit[0]], edit[1])
		files[edit[0]] = strings.Replace(files[edit[0]], edit[1], edit[2], 1)
	}
	for rel, content := range files {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	workspace, err := resources.LoadWorkspaceFromDir(context.Background(), root)
	require.NoError(t, err)
	return workspace
}

const cellDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: api
  template:
    metadata:
      labels:
        app.kubernetes.io/name: api
    spec:
      serviceAccountName: api
      containers:
        - name: api
          image: registry.example.test/acme/api:1.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
          ports:
            - name: grpc
              containerPort: 9090
            - name: http
              containerPort: 3000
        - name: proxy
          image: registry.example.test/mesh/proxy@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
---
apiVersion: v1
kind: Service
metadata:
  name: api
spec:
  selector:
    app.kubernetes.io/name: api
  ports:
    - name: grpc
      port: 9090
      targetPort: grpc
    - name: http
      port: 8080
      targetPort: http
---
apiVersion: batch/v1
kind: Job
metadata:
  name: api-migrate
spec:
  template:
    metadata:
      labels:
        codefly.dev/bootstrap-service: api
    spec:
      serviceAccountName: api
      restartPolicy: OnFailure
      containers:
        - name: api
          image: registry.example.test/acme/api-migrate@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
`

// unitsWithPorts is the unit graph as the render records it for a hosted
// environment: each endpoint with the Service port and container port the
// render resolved, which the cell file reads back.
func unitsWithPorts(module, service string) []InventoryUnit {
	units := promotableServiceGraph(module, []string{service})
	for index := range units {
		if units[index].Name == service {
			units[index].Endpoints = []InventoryEndpoint{{Name: "grpc", Port: 9090, TargetPort: 9090}, {Name: "http", Port: 8080, TargetPort: 3000}}
		}
	}
	return units
}

func renderCellTree(t *testing.T, workspace *resources.Workspace, module, service, namespace, environment string) RenderResult {
	t.Helper()
	return renderCellTreeWith(t, &RenderOptions{
		Destination: moduleRenderDestination(workspace, environment, module),
		Module:      module, Environment: environment, Namespace: namespace, AppProject: "acme-" + environment,
		Promotable: true, OwnedPath: "deployments/modules/" + module,
		Units:   unitsWithPorts(module, service),
		Package: &InventoryPackage{ID: "acme/" + module, Version: "1.2.0"},
	}, service, environment)
}

// renderCellTreeWith renders one unit of the cell fixture under the options
// given, so a test can render a module that delivers a module manifest.
func renderCellTreeWith(t *testing.T, options *RenderOptions, service, environment string) RenderResult {
	t.Helper()
	return renderCellTreeFrom(t, options, service, environment, cellDeployment)
}

// renderCellTreeImage renders the cell fixture's unit with its first container
// pinned to digest: a rebuild of that service.
func renderCellTreeImage(t *testing.T, workspace *resources.Workspace, module, service, namespace, environment, digest string) RenderResult {
	t.Helper()
	deployment := strings.Replace(cellDeployment, "sha256:"+strings.Repeat("a", 64), digest, 1)
	require.NotEqual(t, cellDeployment, deployment)
	return renderCellTreeFrom(t, &RenderOptions{
		Destination: moduleRenderDestination(workspace, environment, module),
		Module:      module, Environment: environment, Namespace: namespace, AppProject: "acme-" + environment,
		Promotable: true, OwnedPath: "deployments/modules/" + module,
		Units:   unitsWithPorts(module, service),
		Package: &InventoryPackage{ID: "acme/" + module, Version: "1.2.0"},
	}, service, environment, deployment)
}

func renderCellTreeFrom(t *testing.T, options *RenderOptions, service, environment, deployment string) RenderResult {
	t.Helper()
	result, err := RenderOwnedTree(context.Background(), options, func(_ context.Context, root string) error {
		overlay := filepath.Join(root, "services", service, "overlays", environment)
		if err := os.MkdirAll(overlay, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(overlay, kustomizationFile), []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - deployment.yaml\n"), 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(overlay, "deployment.yaml"), []byte(strings.ReplaceAll(deployment, "name: api", "name: "+service)), 0o644)
	})
	require.NoError(t, err)
	return result
}

// The cell file's shape, as its consumer reads it: one namespace per rendered
// module; each workload with the account and SPIFFE ID it runs as, its pinned
// containers, the release it comes from, the endpoints it serves with the
// container port the mesh authorizes and the Service port an edge route uses,
// who the composition says calls them, the ingress into them, the bindings
// the environment declares, and the egress a service is granted.
func TestCellFileInventoriesEveryRenderedWorkload(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	result, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	require.Equal(t, []string{"billing", "shop"}, result.Modules)
	require.Empty(t, result.Skipped)
	require.False(t, result.Source, "a workspace that is not a git checkout names no source commit, and says so")
	require.Equal(t, filepath.Join(workspace.Dir(), "deployments", "cells", "staging", "cell.yaml"), result.Path)
	data, err := os.ReadFile(result.Path)
	require.NoError(t, err)
	file, err := cellfile.Parse(data)
	require.NoError(t, err)
	require.Equal(t, "region-a", file.Coordinate)
	require.Equal(t, "platform-host", file.Component)
	require.Equal(t, "acme", file.Domain)
	require.Equal(t, "cluster.example", file.TrustDomain, "carried at the top level so a reader re-derives every spiffe_id")
	require.Nil(t, file.Source)
	require.Len(t, file.Namespaces, 2)
	require.Equal(t, "acme-billing", file.Namespaces[0].Name)
	shop := file.Namespaces[1]
	require.Equal(t, "acme-shop", shop.Name)
	require.Len(t, shop.Workloads, 2, "the bootstrap Job is a declared workload with its own image")
	api := shop.Workloads[0]
	require.Equal(t, "api", api.Name)
	require.Equal(t, kindDeployment, api.Kind)
	require.Equal(t, map[string]string{"app.kubernetes.io/name": "api"}, api.Selector)
	require.Equal(t, "shop/api", api.Service)
	require.Equal(t, "api", api.ServiceAccount)
	require.Equal(t, "spiffe://cluster.example/ns/acme-shop/sa/api", api.SPIFFEID)
	require.Equal(t, "api", api.Authenticating, "the container named after the service authenticates; the proxy never does")
	require.False(t, api.Verifier, "the host's delivery API is another module's service")
	require.Equal(t, []string{"identity", "vault"}, api.Bindings, "the environment's cell declaration, sorted")
	require.True(t, api.CloudIdentity)
	require.Equal(t, []cellfile.Container{
		{Name: "api", Image: cellfile.Image{Repository: "registry.example.test/acme/api", Digest: "sha256:" + strings.Repeat("a", 64)}},
		{Name: "proxy", Image: cellfile.Image{Repository: "registry.example.test/mesh/proxy", Digest: "sha256:" + strings.Repeat("b", 64)}},
	}, api.Containers, "a tag is dropped from the repository; the digest is the identity")
	require.Equal(t, &cellfile.Release{Publisher: "acme", Name: "shop", Version: "1.2.0"}, api.Release)
	require.Equal(t, []cellfile.Endpoint{
		{Name: "grpc", API: "grpc", Port: 9090, ServicePort: 9090, Consumers: []string{"billing/ledger", "shop/api"}},
		{Name: "http", API: "http", Port: 3000, ServicePort: 8080, Consumers: []string{"shop/api"}, Presenter: true},
	}, api.Endpoints, "port is the container port the mesh authorizes, service_port the Service's, both as the render resolved and recorded them; the grpc endpoint has a declared consumer; a service that renders a bootstrap Job names itself on every endpoint, so the Job's identity is admitted to the service it bootstraps; and the endpoint the environment declares as a presenter carries that fact for the cell to front it with a protected waypoint")
	require.Equal(t, []cellfile.Ingress{{Endpoint: "http", Hosts: []string{"shop.example.test"}}}, api.Ingress, "the route lands on an endpoint the service exposes publicly")
	require.Nil(t, shop.Delivery, "a module that renders no module manifest has no delivery carrier")
	migrate := shop.Workloads[1]
	require.Equal(t, "api-migrate", migrate.Name)
	require.Equal(t, kindJob, migrate.Kind)
	require.Equal(t, map[string]string{"codefly.dev/bootstrap-service": "api"}, migrate.Selector, "a Job's pods are selected by its template labels")
	require.Empty(t, migrate.Endpoints, "a bootstrap Job serves none of the service's endpoints")
	require.Empty(t, migrate.Ingress)
	require.Equal(t, "api", migrate.Authenticating, "a single container is the authenticating one")
	require.Equal(t, []cellfile.Egress{{Service: "shop/api", Hosts: []cellfile.EgressHost{{Name: "api.github.com", Port: 8443}, {Name: "identity.example.test", Port: 443}}}}, shop.Egress,
		"egress hosts are the environment's declaration, each with the port it is reached on made explicit")
	require.Equal(t, []cellfile.Egress{{Service: "billing/ledger", CIDRs: []string{"203.0.113.0/24"}}}, file.Namespaces[0].Egress)
	ledger := file.Namespaces[0].Workloads[0]
	require.True(t, ledger.Verifier, "the serving workload of the host's delivery endpoint is the verifier")
	require.False(t, file.Namespaces[0].Workloads[1].Verifier, "its bootstrap Job is not")
	for _, forbidden := range []string{"generation", "ownership_domain", "removed", "visibility", "allow_modules"} {
		require.NotContains(t, string(data), forbidden, "an inventory regenerated whole carries no generation or tombstone, and nothing its reader refuses")
	}
	again, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	same, err := os.ReadFile(again.Path)
	require.NoError(t, err)
	require.Equal(t, string(data), string(same), "a second render with nothing changed writes identical bytes")
}

// A tree rendered for another environment describes another cell: it is never
// merged in, and a composed module whose only render is for another
// environment has none for this one, so the file is refused rather than
// written without it.
func TestCellFileSkipsTreesRenderedForAnotherEnvironment(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "production")
	_, err := RenderCell(context.Background(), workspace, env)
	require.Error(t, err)
	require.Contains(t, err.Error(), "composed module(s) billing")
	require.Contains(t, err.Error(), "codefly deploy gitops render billing --env staging")
}

// A working render is never committed, so a single-module render on a fresh
// checkout holds no render of any other module. That render must move its own
// module's approvals and nothing else's: the file written is the one on disk
// with the rendered module's entries moved to the render's — the other
// module's namespace byte for byte as it was, a module the composition no
// longer declares dropped — and it is the file a whole render writes once the
// missing render is back. This is the Aurora incident of 2026-11-12: a
// single-module render left the cell approving the old digests, and the
// promotion merged a tree the cell refused every pod of.
func TestASingleModuleRenderMovesOnlyItsOwnApprovals(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	whole, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	require.Empty(t, whole.Carried)
	before := readCellFile(t, whole.Path)

	// The file on disk also carries a module the composition no longer
	// declares, as a file from an older composition does.
	stale := readCellFile(t, whole.Path)
	stale.Namespaces = append(stale.Namespaces, cellfile.Namespace{Name: "acme-legacy", Module: "legacy"})
	require.NoError(t, writeCell(stale, whole.Path))

	// A fresh checkout: billing's render is gone, shop is rebuilt.
	require.NoError(t, os.RemoveAll(moduleRenderDestination(workspace, "staging", "billing")))
	rebuilt := "sha256:" + strings.Repeat("e", 64)
	renderCellTreeImage(t, workspace, "shop", "api", "acme-shop", "staging", rebuilt)
	single, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	require.Equal(t, []string{"shop"}, single.Modules)
	require.Equal(t, []string{"billing"}, single.Carried)
	after := readCellFile(t, single.Path)
	require.Equal(t, []string{"acme-billing", "acme-shop"}, namespaceNames(after), "the undeclared module is dropped, the composed ones stay")
	require.Equal(t, cellNamespaceOf(t, before, "billing"), cellNamespaceOf(t, after, "billing"), "billing's entries are as the file had them")
	shop := cellNamespaceOf(t, after, "shop")
	require.Equal(t, rebuilt, shop.Workloads[0].Containers[0].Image.Digest, "the rebuilt container's approval moved")
	require.Equal(t, cellNamespaceOf(t, before, "shop").Workloads[0].Containers[1], shop.Workloads[0].Containers[1], "the other container's did not")
	require.Equal(t, before.Source, after.Source)

	// With billing's render back, the whole render writes the same file.
	singleBytes, err := os.ReadFile(single.Path)
	require.NoError(t, err)
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	again, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	require.Equal(t, []string{"billing", "shop"}, again.Modules)
	require.Empty(t, again.Carried)
	wholeBytes, err := os.ReadFile(again.Path)
	require.NoError(t, err)
	require.Equal(t, string(wholeBytes), string(singleBytes), "the single-module render wrote what the whole render writes")
}

// With no render of a composed module in the checkout AND no cell file on
// disk describing it, nothing says what that module delivers, so the render
// refuses the cell file by name, with the command that renders it, rather
// than write one that would withdraw every workload the module delivers.
func TestCellFileRefusesToDropAComposedModuleNothingDescribes(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	_, err := RenderCell(context.Background(), workspace, env)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cell file is not written")
	require.Contains(t, err.Error(), "composed module(s) billing")
	require.Contains(t, err.Error(), "codefly deploy gitops render billing --env staging")
	path, err := CellPath(workspace, env)
	require.NoError(t, err)
	require.NoFileExists(t, path)

	// A file on disk that does not describe the module is no better.
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	full, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	file := readCellFile(t, full.Path)
	file.Namespaces = slices.DeleteFunc(file.Namespaces, func(namespace cellfile.Namespace) bool { return namespace.Module == "billing" })
	require.NoError(t, writeCell(file, full.Path))
	before, err := os.ReadFile(full.Path)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(moduleRenderDestination(workspace, "staging", "billing")))
	_, err = RenderCell(context.Background(), workspace, env)
	require.Error(t, err)
	require.Contains(t, err.Error(), "composed module(s) billing")
	after, err := os.ReadFile(full.Path)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after), "a refused cell file leaves the one on disk untouched")
}

func readCellFile(t *testing.T, path string) *cellfile.File {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	file, err := cellfile.Parse(data)
	require.NoError(t, err)
	return file
}

func namespaceNames(file *cellfile.File) []string {
	names := make([]string, 0, len(file.Namespaces))
	for _, namespace := range file.Namespaces {
		names = append(names, namespace.Name)
	}
	return names
}

func cellNamespaceOf(t *testing.T, file *cellfile.File, module string) cellfile.Namespace {
	t.Helper()
	index := slices.IndexFunc(file.Namespaces, func(namespace cellfile.Namespace) bool { return namespace.Module == module })
	require.GreaterOrEqual(t, index, 0, "no namespace of module %s", module)
	return file.Namespaces[index]
}

// The cell file is derived from the composition, not from whatever records
// the checkout holds. A module removed from `modules:` leaves its render
// record behind (and so does one that was never composed here), and the file
// used to read it back: the module kept its namespace, workloads and consumer
// edges in the cell after the composition dropped it. The render now leaves
// such records out of the file, deletes them — nothing could render them again
// — and says so.
func TestRenderCellPrunesTheRecordOfAModuleTheCompositionNoLongerDeclares(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	// Records left by modules the composition does not declare: one for this
	// environment, one rendered for another. Neither can be rendered again, but
	// the other environment's lives in that environment's working render: this
	// environment's cell neither reads nor prunes it.
	renderCellTreeWith(t, &RenderOptions{
		Destination: moduleRenderDestination(workspace, "staging", "proposals"),
		Module:      "proposals", Environment: "staging", Namespace: "acme-proposals", AppProject: "acme-staging",
		Promotable: true, OwnedPath: "deployments/modules/proposals", Units: unitsWithPorts("proposals", "web"),
	}, "web", "staging")
	renderCellTreeWith(t, &RenderOptions{
		Destination: moduleRenderDestination(workspace, "production", "compute"),
		Module:      "compute", Environment: "production", Namespace: "acme-compute", AppProject: "acme-production",
		Promotable: true, OwnedPath: "deployments/modules/compute", Units: unitsWithPorts("compute", "worker"),
	}, "worker", "production")

	result, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	require.Equal(t, []string{"billing", "shop"}, result.Modules)
	require.Empty(t, result.Skipped, "a record of an undeclared module is pruned, not reported as another environment's")
	require.Equal(t, []string{".codefly/renders/staging/modules/proposals"}, result.Removed)
	require.NoDirExists(t, moduleRenderDestination(workspace, "staging", "proposals"))
	require.DirExists(t, moduleRenderDestination(workspace, "production", "compute"), "another environment's render is never touched")
	require.DirExists(t, moduleRenderDestination(workspace, "staging", "shop"))

	data, err := os.ReadFile(result.Path)
	require.NoError(t, err)
	file, err := cellfile.Parse(data)
	require.NoError(t, err)
	names := make([]string, 0, len(file.Namespaces))
	for _, namespace := range file.Namespaces {
		names = append(names, namespace.Name)
	}
	require.Equal(t, []string{"acme-billing", "acme-shop"}, names)
	require.NotContains(t, string(data), "proposals")
}

// A workload whose authenticating container cannot be told from a sidecar is
// refused by name rather than guessed.
func TestCellFileRefusesAWorkloadWhoseAuthenticatingContainerCannotBeTold(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	result := renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	rendered := filepath.Join(result.Path, "services", "api", "overlays", "staging", "deployment.yaml")
	data, err := os.ReadFile(rendered)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(rendered, []byte(strings.Replace(string(data), "- name: api\n          image: registry.example.test/acme/api:", "- name: web\n          image: registry.example.test/acme/api:", 1)), 0o644))
	_, err = RenderCell(context.Background(), workspace, env)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot be told from a sidecar")
}

// A sibling tree rendered by another CLI (another inventory schema) is a tree
// to render again: the stale-consumer walk names it on every group the module
// consumes instead of refusing, so a schema move converges module by module,
// and the cell file says which render it is still owed.
func TestAnOlderSiblingRenderIsReportedStaleNotFatal(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	older := filepath.Join(moduleRenderDestination(workspace, "staging", "billing"), InventoryFilename)
	data, err := os.ReadFile(older)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(older, []byte(strings.Replace(string(data), `"schemaVersion": `+strconvItoa(SchemaVersion), `"schemaVersion": 7`, 1)), 0o644))
	stale, err := staleGroupConsumers(workspace.Dir(), "shop", "staging", map[string]string{"shop": "d1", "shared": "d2"})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"shop": {"billing"}, "shared": {"billing"}}, stale)
	_, err = RenderCell(context.Background(), workspace, env)
	require.Error(t, err)
	require.Contains(t, err.Error(), "render billing again for staging")
	require.ErrorIs(t, err, ErrUnsupportedInventorySchema)
}

func strconvItoa(value int) string { return fmt.Sprint(value) }

// A Job an agent renders without pod labels is labelled at render with its
// name and kind, so the cell file carries a selector for it; a labelled Job
// keeps its own labels.
func TestRenderLabelsAnUnlabelledJobTemplateSoTheCellCanSelectIt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "job.yaml")
	require.NoError(t, os.WriteFile(path, []byte("apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: evidence\nspec:\n  template:\n    spec:\n      containers:\n        - name: evidence\n          image: r/e@sha256:"+strings.Repeat("a", 64)+"\n---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: labelled\nspec:\n  template:\n    metadata:\n      labels:\n        app: labelled\n    spec:\n      containers:\n        - name: labelled\n          image: r/l@sha256:"+strings.Repeat("b", 64)+"\n"), 0o644))
	require.NoError(t, labelPodTemplates(context.Background(), root))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	manifests, _, err := decodeYAML("job.yaml", data)
	require.NoError(t, err)
	evidence, err := podSelector(manifests, "evidence", kindJob)
	require.NoError(t, err)
	require.Equal(t, map[string]string{workloadLabel: "evidence", workloadKindLabel: "job"}, evidence)
	labelled, err := podSelector(manifests, "labelled", kindJob)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"app": "labelled"}, labelled)
}

// writeConfiguredWorkspace composes shop/api (grpc, http), billing/ledger,
// which declares the platform group, and audit/reader, which does not; the
// staging platform group carries gateway=<value>.
func writeConfiguredWorkspace(t *testing.T, value string) *resources.Workspace {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		resources.WorkspaceConfigurationName:                                                          "name: acme\nlayout: modules\nmodules:\n  - name: shop\n  - name: billing\n  - name: audit\nenvironments:\n  - name: staging\n    namespace: acme\n",
		filepath.Join("configurations", "staging", "platform.env"):                                    "gateway=" + value + "\n",
		filepath.Join("modules", "shop", resources.ModuleConfigurationName):                           "kind: module\nname: shop\nservices:\n  - name: api\n",
		filepath.Join("modules", "shop", "services", "api", resources.ServiceConfigurationName):       cellServiceYAML("api"),
		filepath.Join("modules", "billing", resources.ModuleConfigurationName):                        "kind: module\nname: billing\nservices:\n  - name: ledger\n",
		filepath.Join("modules", "billing", "services", "ledger", resources.ServiceConfigurationName): cellServiceYAML("ledger") + "workspace-configuration-dependencies:\n  - platform\n",
		filepath.Join("modules", "audit", resources.ModuleConfigurationName):                          "kind: module\nname: audit\nservices:\n  - name: reader\n",
		filepath.Join("modules", "audit", "services", "reader", resources.ServiceConfigurationName):   cellServiceYAML("reader"),
	}
	for rel, content := range files {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	workspace, err := resources.LoadWorkspaceFromDir(context.Background(), root)
	require.NoError(t, err)
	return workspace
}

// A service that reads ${endpoint:…} through a group it declares dials that
// endpoint, so it is the endpoint's consumer exactly as a service dependency
// would make it; a service that does not declare the group is not.
func TestAConfiguredEndpointReferenceIsAConsumerEdge(t *testing.T) {
	workspace := writeConfiguredWorkspace(t, "${endpoint:shop/api/http}")
	consumers, configured, err := endpointConsumers(context.Background(), workspace, selectedEnvironment(t, workspace, "staging"))
	require.NoError(t, err)
	require.Equal(t, []string{"billing/ledger"}, consumers["shop/api/http"], "audit/reader declares no platform group")
	require.Empty(t, consumers["shop/api/grpc"], "the reference names one endpoint, not the service")
	require.Equal(t, []string{"cell: billing/ledger reaches shop/api/http through platform/gateway; declared by the configuration, not by a service dependency"}, configured)
}

func TestAConfiguredReferenceToAnUnknownEndpointIsRefused(t *testing.T) {
	workspace := writeConfiguredWorkspace(t, "http://${endpoint:shop/api/workload}")
	_, _, err := endpointConsumers(context.Background(), workspace, selectedEnvironment(t, workspace, "staging"))
	require.EqualError(t, err, "service billing/ledger reads platform/gateway = ${endpoint:shop/api/workload}, but service shop/api declares no such endpoint")
	workspace = writeConfiguredWorkspace(t, "${endpoint:shop/missing/http}")
	_, _, err = endpointConsumers(context.Background(), workspace, selectedEnvironment(t, workspace, "staging"))
	require.ErrorContains(t, err, "but the workspace composes no service shop/missing")
}

// A route onto an endpoint the service does not declare, or does not expose
// publicly, refuses the render by route, service and endpoint, as the mesh
// render does: the cell must never admit an edge onto an internal listener.
func TestCellFileRefusesIngressOntoAnEndpointThatIsNotPublic(t *testing.T) {
	service := filepath.Join("modules", "shop", "services", "api", resources.ServiceConfigurationName)
	for name, edit := range map[string][3]string{
		"not public":   {service, "    exposure: public\n", "    exposure: none\n"},
		"not declared": {resources.WorkspaceConfigurationName, "endpoint: http", "endpoint: admin"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace := writeCellWorkspace(t, edit)
			env := selectedEnvironment(t, workspace, "staging")
			renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
			_, err := RenderCell(context.Background(), workspace, env)
			require.Error(t, err)
			if name == "not public" {
				require.ErrorContains(t, err, `ingress route shop-http routes onto shop/api endpoint "http", which the service declares "none", not public`)
			} else {
				require.ErrorContains(t, err, `ingress route shop-http routes onto shop/api endpoint "admin", which the service does not declare`)
			}
		})
	}
}

// A render — no publish — of a hosted environment declares the delivery
// carrier of every module that renders a module manifest, and of no other,
// identical to the pod of the Job publish writes to POST that manifest: the
// render never writes that Job, so the carrier is the Job's own rule, never a
// Job read off the tree.
func TestCellFileDeclaresTheCarrierOfEveryModuleThatRendersAManifest(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	result := renderCellTreeWith(t, &RenderOptions{
		Destination: moduleRenderDestination(workspace, "staging", "shop"),
		Module:      "shop", Environment: "staging", Namespace: "acme-shop", AppProject: "acme-staging",
		Promotable: true, OwnedPath: "deployments/modules/shop", Workspace: "acme", Host: env.Host,
		Units:   unitsWithPorts("shop", "api"),
		Package: &InventoryPackage{ID: "acme/shop", Version: "1.2.0"},
		Instance: &ModuleInstance{
			Kind: solutionhost.KindModule, Name: "shop", Package: "acme/shop", Version: "1.2.0",
			Identities: []IdentityWorkload{{Service: "api", Path: "services/api"}},
			Endpoints:  []solutionhost.Endpoint{{Name: "grpc", Service: "api", API: "grpc", Address: "http://api.acme-shop.svc.cluster.local:9090"}},
			Authority:  &solutionhost.Authority{Principal: "shop"},
		},
	}, "api", "staging")
	require.NotEmpty(t, result.Inventory.ModuleManifestPath, "the fixture renders a module manifest")
	require.NoFileExists(t, filepath.Join(result.Path, filepath.FromSlash(moduleManifestOverlay("staging")), "deliver-"+deliveryManifest+".yaml"), "a render never writes the delivery Job")
	require.FileExists(t, filepath.Join(result.Path, filepath.FromSlash(moduleManifestOverlay("staging")), "delivery-service-account.yaml"), "it writes the account the Job runs as")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	cell, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	data, err := os.ReadFile(cell.Path)
	require.NoError(t, err)
	file, err := cellfile.Parse(data)
	require.NoError(t, err)
	require.Nil(t, file.Namespaces[0].Delivery, "billing renders no module manifest")
	shop := file.Namespaces[1]
	require.NotNil(t, shop.Delivery, "a render, without publish, declares the carrier")

	// Each Job publish writes — a manifest's, and the envelope's from the
	// host's namespace — read back as a cell reads a pod: one carrier.
	for kind, path := range map[string]string{deliveryManifest: manifestDeliveryPath, deliveredEnvelopeKind: envelopeDeliveryPath} {
		directory := t.TempDir()
		job, err := renderDeliveryJob(directory, deliveryJobName(kind, "shop", "staging", [][]byte{[]byte("carrier")}), "acme-shop",
			kind, path, testDeliveryTarget(), []deliveryDocument{{ConfigMap: "manifest", Key: "signed.yaml", Name: "shop.json"}})
		require.NoError(t, err)
		requireTheAdmittedCarrier(t, directory, job, shop.Delivery)
	}
}

// requireTheAdmittedCarrier reads a rendered delivery Job's pod as a cell
// reads one and requires it to be the carrier the cell declares.
func requireTheAdmittedCarrier(t *testing.T, directory, job string, declared *cellfile.Delivery) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(directory, job))
	require.NoError(t, err)
	documents, _, err := decodeYAML(job, body)
	require.NoError(t, err)
	require.Len(t, documents, 1)
	rendered := documents[0]
	selector, err := podSelector(documents, metadataString(rendered.value, "name"), rendered.kind)
	require.NoError(t, err)
	spec, ok := podSpec(rendered)
	require.True(t, ok)
	containers := sliceField(spec, "containers")
	require.Len(t, containers, 1)
	container, _ := containers[0].(map[string]any)
	repository, digest, err := splitPinnedImage(fmt.Sprint(container["image"]))
	require.NoError(t, err)
	account := fmt.Sprint(spec["serviceAccountName"])
	require.Equal(t, &cellfile.Delivery{
		Kind: rendered.kind, Selector: selector, ServiceAccount: account,
		SPIFFEID:  "spiffe://cluster.example/ns/acme-shop/sa/" + account,
		Container: fmt.Sprint(container["name"]), Image: cellfile.Image{Repository: repository, Digest: digest},
	}, declared)
	require.Equal(t, deliveryServiceAccount, account, "the delivery account in the module's namespace")
}

// TestAHostStatingAnEnvelopeCarriesDelivery: the module hosting the delivery
// API carries the delivery Job when the composition states the environment's
// envelope, though it renders no manifest of its own.
func TestAHostStatingAnEnvelopeCarriesDelivery(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, resources.WorkspaceConfigurationName), []byte("name: acme\nlayout: modules\n"), 0o644))
	workspace, err := resources.LoadWorkspaceFromDir(context.Background(), root)
	require.NoError(t, err)
	env := &environments.Environment{Name: "staging", Host: testHost()}
	host := &Inventory{Module: "platform", HostsDelivery: true}
	carries, err := carriesDelivery(workspace, env, host)
	require.NoError(t, err)
	require.False(t, carries, "no envelope stated, no manifest rendered")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "configurations", "staging"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "configurations", "staging", "module-envelope.json"), []byte(`{"principals":{}}`), 0o644))
	carries, err = carriesDelivery(workspace, env, host)
	require.NoError(t, err)
	require.True(t, carries)
	carries, err = carriesDelivery(workspace, env, &Inventory{Module: "crm"})
	require.NoError(t, err)
	require.False(t, carries, "only the host delivers the envelope")
}

// An image is pinned by a sha256 image-manifest digest and nothing else: an
// `@` followed by another algorithm, a short digest or upper-case hex is a
// digest no running pod reports, and is refused.
func TestOnlyASha256DigestPinsAnImage(t *testing.T) {
	// The tag is informational: a build pushed under a build-qualified tag (an
	// agent the workspace overrides) is deployed under the release's tag with
	// its own digest, and the cell names the repository and that digest alone.
	for _, tag := range []string{":1.2.0", ":1.2.0-build.0123456789abcdef", ""} {
		repository, digest, err := splitPinnedImage("registry.example.test/acme/api" + tag + "@sha256:" + strings.Repeat("a", 64))
		require.NoError(t, err)
		require.Equal(t, "registry.example.test/acme/api", repository, tag)
		require.Equal(t, "sha256:"+strings.Repeat("a", 64), digest, tag)
	}
	for _, image := range []string{
		"registry.example.test/acme/api:1.2.0",
		"registry.example.test/acme/api@latest",
		"registry.example.test/acme/api@sha256:abc",
		"registry.example.test/acme/api@sha512:" + strings.Repeat("a", 64),
		"registry.example.test/acme/api@sha256:" + strings.Repeat("A", 64),
		"@sha256:" + strings.Repeat("a", 64),
	} {
		_, _, err := splitPinnedImage(image)
		require.ErrorContains(t, err, "is not pinned by digest", image)
	}
}

// A file the render cannot decode stops the labelling, by name, rather than
// leaving a Job the cell cannot select.
func TestLabellingRefusesAManifestItCannotDecode(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "job.yaml"), []byte("kind: Job\nmetadata: [unclosed\n"), 0o644))
	require.ErrorContains(t, labelPodTemplates(context.Background(), root), "label the pod templates of job.yaml")
}

// A workload selected by the carrier's label would be admitted as the
// carrier: refused by name.
func TestCellFileRefusesAWorkloadSelectedByTheCarrierLabel(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	result := renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	rendered := filepath.Join(result.Path, "services", "api", "overlays", "staging", "deployment.yaml")
	data, err := os.ReadFile(rendered)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(rendered, []byte(strings.ReplaceAll(string(data), "app.kubernetes.io/name: api", deliveryLabel+": "+deliveryManifest)), 0o644))
	_, err = RenderCell(context.Background(), workspace, env)
	require.ErrorContains(t, err, `workload api selects its pods by the "codefly.dev/delivery" label, which is reserved for the delivery Job`)
}

// writeExecutorWorkspace composes shop/api, which publishes a gRPC operation
// and serves a connect endpoint, and runtime/worker, which installs the
// prepared bindings. Neither declares a dependency on the other: the owner
// publishes, the executor installs, and the reach exists only in the prepared
// index.
func writeExecutorWorkspace(t *testing.T, endpoint string) *resources.Workspace {
	t.Helper()
	root := t.TempDir()
	apiYAML := devServiceYAML("api") + "endpoints:\n  - name: connect\n    api: connect\n  - name: grpc\n    api: grpc\n  - name: rest\n    api: rest\n"
	index := `{"schema":"codefly/runnable-operations/v1","workspace":"acme","module":"shop","operations":[` +
		`{"name":"shop-` + endpoint + `-sync","version":"0.1.0","digest":"d","service":"api","endpoint":"` + endpoint + `","method":"/shop.v1.Shop/Sync","path":"contracts/runnables/shop/` + endpoint + `/Sync"}]}`
	files := map[string]string{
		"configurations/staging/runnable-tools.env":                                                   `RUNTIME=["SHOP__SHOP_` + strings.ToUpper(endpoint) + `_SYNC"]` + "\n",
		"configurations/staging/runnable-bindings.env":                                                "SHOP__SHOP_" + strings.ToUpper(endpoint) + "_SYNC=" + preparedValue(t) + "\n",
		resources.WorkspaceConfigurationName:                                                          "name: acme\nlayout: modules\nmodules:\n  - name: shop\n  - name: runtime\nenvironments:\n  - name: staging\n    namespace: acme\n",
		filepath.Join("modules", "shop", resources.ModuleConfigurationName):                           "kind: module\nname: shop\nservices:\n  - name: api\n",
		filepath.Join("modules", "shop", "services", "api", resources.ServiceConfigurationName):       apiYAML,
		filepath.Join("modules", "shop", "contracts", "runnables", "index.json"):                      index,
		filepath.Join("modules", "runtime", resources.ModuleConfigurationName):                        "kind: module\nname: runtime\nservices:\n  - name: worker\n",
		filepath.Join("modules", "runtime", "services", "worker", resources.ServiceConfigurationName): cellServiceYAML("worker") + "workspace-configuration-dependencies:\n  - runnable-bindings\n",
	}
	for rel, content := range files {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	workspace, err := resources.LoadWorkspaceFromDir(context.Background(), root)
	require.NoError(t, err)
	return workspace
}

// The reach a composition PREPARES is an edge in the cell exactly as a
// declared dependency is. Without it the cell admits nobody on the owner's
// endpoint, the mesh denies the executor's call, and the executor reports an
// owner that did not answer — the state this derivation makes unreachable.
func TestThePreparedRunnableReachIsAConsumerEdge(t *testing.T) {
	t.Run("a gRPC operation is called over its service's connect endpoint", func(t *testing.T) {
		workspace := writeExecutorWorkspace(t, "grpc")
		consumers, configured, err := endpointConsumers(context.Background(), workspace, selectedEnvironment(t, workspace, "staging"))
		require.NoError(t, err)
		require.Equal(t, []string{"runtime/worker"}, consumers["shop/api/connect"])
		require.Empty(t, consumers["shop/api/grpc"], "no call is sent to the gRPC port")
		require.Empty(t, consumers["shop/api/rest"])
		require.Contains(t, configured, "cell: runtime/worker reaches shop/api/connect through the runnable bindings it installs; prepared by the composition, not declared by either service")
	})
	t.Run("an environment's runnable-call-endpoint receives every prepared call", func(t *testing.T) {
		workspace := writeExecutorWorkspace(t, "grpc")
		env := selectedEnvironment(t, workspace, "staging")
		env.RunnableCallEndpoint = "shop/api/rest"
		consumers, configured, err := endpointConsumers(context.Background(), workspace, env)
		require.NoError(t, err)
		require.Equal(t, []string{"runtime/worker"}, consumers["shop/api/rest"], "the executor calls the call endpoint")
		require.Empty(t, consumers["shop/api/connect"], "no prepared call goes to the owner's listener")
		require.Contains(t, configured, "cell: runtime/worker reaches shop/api/rest through the runnable bindings it installs; the environment sends every prepared call to its runnable-call-endpoint")
	})
	t.Run("a REST operation is called on the endpoint it is published on", func(t *testing.T) {
		workspace := writeExecutorWorkspace(t, "rest")
		consumers, _, err := endpointConsumers(context.Background(), workspace, selectedEnvironment(t, workspace, "staging"))
		require.NoError(t, err)
		require.Equal(t, []string{"runtime/worker"}, consumers["shop/api/rest"])
		require.Empty(t, consumers["shop/api/connect"])
	})
	t.Run("an operation published on an endpoint the owner does not declare is refused", func(t *testing.T) {
		workspace := writeExecutorWorkspace(t, "workload")
		_, _, err := endpointConsumers(context.Background(), workspace, selectedEnvironment(t, workspace, "staging"))
		require.EqualError(t, err, "module shop derived operation shop-workload-sync: service api publishes it on endpoint workload, which that service does not declare")
	})
}

// The cell must say WHICH endpoint is the delivery API, not only which
// workload serves it. A consumer deriving what may reach the delivery API has
// to resolve a port, and the verifier flag alone leaves it nothing to resolve:
// one workload serves every endpoint of its service, so the flag is identical
// whichever endpoint the host names. A consumer with only that fact must guess
// — by the endpoint's api, which is how a connect-typed delivery API came to
// be granted on a REST port — so the name is carried verbatim, resolved by
// whoever reads it.
func TestTheCellNamesTheDeliveryEndpointAndNotOnlyItsWorkload(t *testing.T) {
	host := "      delivery: billing/ledger/http"
	for _, declared := range []string{"billing/ledger/http", "billing/ledger/grpc"} {
		t.Run(declared, func(t *testing.T) {
			workspace := writeCellWorkspace(t, [3]string{
				resources.WorkspaceConfigurationName, host, "      delivery: " + declared,
			})
			env := selectedEnvironment(t, workspace, "staging")
			renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
			renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
			result, err := RenderCell(context.Background(), workspace, env)
			require.NoError(t, err)
			data, err := os.ReadFile(result.Path)
			require.NoError(t, err)
			file, err := cellfile.Parse(data)
			require.NoError(t, err)
			require.Equal(t, declared, file.DeliveryTarget,
				"the host block's delivery identity, verbatim: the same <module>/<service>/<endpoint> spelling the render resolves, never an address or a port")
			require.Contains(t, string(data), "delivery_target: "+declared)
			ledger := file.Namespaces[0].Workloads[0]
			require.True(t, ledger.Verifier,
				"the same workload serves both endpoints, so the verifier flag is identical either way and cannot say which endpoint the host named")
			require.Equal(t, []string{"grpc", "http"}, []string{ledger.Endpoints[0].Name, ledger.Endpoints[1].Name},
				"and both endpoints are inventoried either way, so neither is distinguishable by its presence")
		})
	}
}

// A container declaring an exec probe or an exec lifecycle hook is refused by
// name and field before the cell file approves it: the cell's execution
// admission refuses such a pod (a command of the delivering party's choosing
// runs inside the pod that holds the workload identity), so a cell file that
// described it would approve a workload with zero running replicas. An HTTP
// probe on the same container is admitted.
func TestCellFileRefusesAnExecProbeTheCellWouldRefuse(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	result := renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	rendered := filepath.Join(result.Path, "services", "api", "overlays", "staging", "deployment.yaml")
	data, err := os.ReadFile(rendered)
	require.NoError(t, err)
	const image = "image: registry.example.test/acme/api:1.2.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	require.Contains(t, string(data), image)

	for _, probe := range []struct{ field, yaml string }{
		{"livenessProbe.exec", "livenessProbe:\n            exec:\n              command: [python3, -m, api.server, --health]"},
		{"startupProbe.exec", "startupProbe:\n            exec:\n              command: [true]"},
		{"lifecycle.postStart.exec", "lifecycle:\n            postStart:\n              exec:\n                command: [true]"},
	} {
		require.NoError(t, os.WriteFile(rendered, []byte(strings.Replace(string(data), image, image+"\n          "+probe.yaml, 1)), 0o644))
		_, err = RenderCell(context.Background(), workspace, env)
		require.Error(t, err, probe.field)
		require.Contains(t, err.Error(), "unit shop/api workload api: container api declares "+probe.field)
		require.Contains(t, err.Error(), "Use an HTTP, TCP or gRPC probe")
	}

	httpProbe := "livenessProbe:\n            httpGet:\n              path: /healthz\n              port: http"
	require.NoError(t, os.WriteFile(rendered, []byte(strings.Replace(string(data), image, image+"\n          "+httpProbe, 1)), 0o644))
	_, err = RenderCell(context.Background(), workspace, env)
	require.NoError(t, err, "an HTTP probe is admitted")
}

// A pod template that opts out of the mesh is refused: the cell enrols the
// namespace and its admission refuses a pod that overrides it, so the file
// does not approve one.
func TestCellFileRefusesAPodThatOptsOutOfTheMesh(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	result := renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	rendered := filepath.Join(result.Path, "services", "api", "overlays", "staging", "deployment.yaml")
	data, err := os.ReadFile(rendered)
	require.NoError(t, err)
	const templateLabels = "      labels:\n        app.kubernetes.io/name: api\n"
	require.Contains(t, string(data), templateLabels)

	require.NoError(t, os.WriteFile(rendered, []byte(strings.Replace(string(data), templateLabels, templateLabels+"        istio.io/dataplane-mode: none\n", 1)), 0o644))
	_, err = RenderCell(context.Background(), workspace, env)
	require.ErrorContains(t, err, "unit shop/api workload api: its pod template carries the istio.io/dataplane-mode label, which opts the pod out of the mesh")

	require.NoError(t, os.WriteFile(rendered, []byte(strings.Replace(string(data), templateLabels, templateLabels+"      annotations:\n        ambient.istio.io/bypass-inbound-capture: \"true\"\n", 1)), 0o644))
	_, err = RenderCell(context.Background(), workspace, env)
	require.ErrorContains(t, err, "carries the ambient.istio.io/bypass-inbound-capture annotation")

	// A CronJob's pod template stands under spec.jobTemplate.spec.template;
	// an opt-out there is read where it stands.
	cronJob := `---
apiVersion: batch/v1
kind: CronJob
metadata:
  name: api-sweep
spec:
  schedule: "0 * * * *"
  jobTemplate:
    spec:
      template:
        metadata:
          labels:
            codefly.dev/bootstrap-service: api
            sidecar.istio.io/inject: "false"
        spec:
          serviceAccountName: api
          restartPolicy: OnFailure
          containers:
            - name: api
              image: registry.example.test/acme/api-sweep@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee
`
	require.NoError(t, os.WriteFile(rendered, append([]byte(data), []byte(cronJob)...), 0o644))
	_, err = RenderCell(context.Background(), workspace, env)
	require.ErrorContains(t, err, "workload api-sweep: its pod template carries the sidecar.istio.io/inject label")
}

// A tree rendered for the environment whose module the workspace no longer
// composes — a solution withdrawn from the composition, a module nothing pins
// — refuses the cell file by name, with the tree to remove: described, it
// would approve a workload the composition does not declare; skipped, its
// pods would be refused by the cell while the delivery still runs them.
// Removed, the file is written as before.
func TestCellFileRefusesATreeOfAModuleTheWorkspaceDoesNotCompose(t *testing.T) {
	workspace := writeCellWorkspace(t)
	env := selectedEnvironment(t, workspace, "staging")
	renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
	renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
	withdrawn := renderCellTree(t, workspace, "proposals", "api", "acme-proposals", "staging")

	// The derivation holds the tree; a render satisfies the hold by removing
	// it (TestRenderCellPrunesTheRecordOfAModuleTheCompositionNoLongerDeclares).
	_, _, err := deriveCell(context.Background(), workspace, env)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cell file is not written")
	require.Contains(t, err.Error(), withdrawn.Path+" holds a render of module proposals for staging, but the workspace composes no module of that name")
	require.Contains(t, err.Error(), "remove that render and the module's delivered tree")

	again, err := RenderCell(context.Background(), workspace, env)
	require.NoError(t, err)
	require.Equal(t, []string{"billing", "shop"}, again.Modules)
	require.Equal(t, []string{".codefly/renders/staging/modules/proposals"}, again.Removed)
	require.NoDirExists(t, withdrawn.Path)
}

func TestCellFileCarriesProtectedHTTPPermissions(t *testing.T) {
	for _, tc := range []struct {
		list     string
		consumer string
	}{
		{"[]", ""},
		{"[{consumer: shop/api, method: GET, path: /reports}]", "shop/api"},
		{"[{consumer: billing/ledger, method: GET, path: /reports}]", "billing/ledger"},
	} {
		t.Run(tc.list, func(t *testing.T) {
			workspace := writeCellWorkspace(t, [3]string{resources.WorkspaceConfigurationName, "presenter: [http]", "presenter: [http], permissions: {http: " + tc.list + "}"})
			env := selectedEnvironment(t, workspace, "staging")
			renderCellTree(t, workspace, "shop", "api", "acme-shop", "staging")
			renderCellTree(t, workspace, "billing", "ledger", "acme-billing", "staging")
			result, err := RenderCell(context.Background(), workspace, env)
			if tc.consumer == "billing/ledger" {
				require.ErrorContains(t, err, "undeclared consumer")
				return
			}
			require.NoError(t, err)
			data, err := os.ReadFile(result.Path)
			require.NoError(t, err)
			file, err := cellfile.Parse(data)
			require.NoError(t, err)
			endpoints := file.Namespaces[1].Workloads[0].Endpoints
			require.Nil(t, endpoints[0].Permissions)
			require.NotNil(t, endpoints[1].Permissions)
			if tc.consumer == "" {
				require.Empty(t, *endpoints[1].Permissions)
			} else {
				require.Equal(t, []cellfile.HTTPPermission{{Consumer: tc.consumer, Method: "GET", Path: "/reports"}}, *endpoints[1].Permissions)
			}
		})
	}
}
