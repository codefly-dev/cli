package orchestration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hopv1 "github.com/codefly-dev/authority/libraries/hop/go/gen/authority/hop/v1"
	"github.com/codefly-dev/cli/pkg/environments"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

const (
	appGrants    = `[{"organization":"acme", "solution":"sample","app":"viewer","team":"staff","role":"user"}]`
	appWiring    = "MODULES=sample,owner\nOWNER_CONNECT=${endpoint:authority/hop/http}\n"
	appSelection = "SOLUTION_APP=sample/viewer\n"
	appGrantLine = "SOLUTION_APP_GRANTS=" + appGrants + "\n"
	appView      = `{"title":"Example","actions":[{"label":"Items","operation":"item.list"},{"label":"Save","operation":"item.save"}]}`
)

const appBinding = `schema: codefly/solution-app-bindings/v1
solution: sample
bindings:
  item.list: {audience: owner, binding: items, procedure: /catalog.v1.Service/ListItems, input: empty, scopes: [owner.things:read]}
`

func appWorkspace(t *testing.T, streaming bool) *resources.Workspace {
	t.Helper()
	t.Setenv(resources.CodeflyHomeEnv, filepath.Join(t.TempDir(), "home"))
	t.Setenv(resources.WorkspaceConfigurationOverridesEnvironment, "")
	ws := withBrowserEdge(t, rpcHopWorkspaceWithMethod(t, []string{"catalog"}, nil, func(m *descriptorpb.MethodDescriptorProto) {
		m.Name = proto.String("ListItems")
		m.ServerStreaming = proto.Bool(streaming)
		m.Options = &descriptorpb.MethodOptions{}
		proto.SetExtension(m.Options, hopv1.E_Policy, &hopv1.Policy{
			Requires: []*hopv1.Requirement{{ResourceKind: "owner.things", Actions: []string{"read"}}},
			Carries:  []*hopv1.Requirement{{ResourceKind: "owner.things", Actions: []string{"read_content"}}},
		})
	}))
	for path, data := range map[string]string{
		"modules/authority/services/hop/service.codefly.yaml": "name: hop\nversion: 0.0.0\nagent: {kind: runtime::service, name: go-grpc, version: 0.0.16, publisher: codefly.ai}\nworkspace-configuration-dependencies: [hop-routes]\nendpoints: [{name: http, api: http}, {name: admin, api: http}]\n",
		"workspace.codefly.yaml":                              "name: routes\nlayout: modules\nmodules:\n - name: owner\n - name: authority\n - name: sample\n",
		"modules/sample/module.codefly.yaml":                  "name: sample\nservices: []\n",
		"modules/sample/solution.codefly.yaml":                "schema_version: codefly.solution-manifest/v1\n",
		"modules/sample/module.contract.codefly.yaml": `schema: codefly/module-contract/v1
principal: sample
owner_aware: true
namespaces: [sample]
queues: []
scope_ceilings: []
bindings:
  - id: items
    operations: [invoke]
    audience: {from: catalog/items-audience}
    binding_key: {from: catalog/items-binding}
    calls:
      invoke: [/catalog.v1.Service/ListItems, /catalog.v1.Service/SaveItem]
destinations: []
`,
		"modules/sample/solution.apps.codefly.yaml":         "schema: codefly/solution-apps/v1\nsolution: sample\napps:\n  viewer: [item.list, item.save]\n",
		"modules/sample/apps/viewer/app.codefly.yaml":       "kind: app\nname: viewer\nsolution: sample\noperations: [item.list, item.save]\nui: ./ui\n",
		"modules/sample/apps/viewer/ui/view.json":           appView,
		"modules/sample/solution.app-bindings.codefly.yaml": appBinding,
		"configurations/local/edge.env":                     appWiring + appSelection + appGrantLine,
		"configurations/local/hop.env":                      "MODULES=owner\n",
		"configurations/local/catalog.env":                  "ITEMS_AUDIENCE=owner\nITEMS_BINDING=items\n",
	} {
		writeComposedWorkspaceFile(t, ws.Dir(), path, data)
	}
	reloaded, err := resources.LoadWorkspaceFromDir(t.Context(), ws.Dir())
	require.NoError(t, err)
	return reloaded
}

func TestEdgeAppOnlyRequestsRequiredScopes(t *testing.T) {
	ws := appWorkspace(t, false)
	reader, err := flowConfigurationReader(t.Context(), ws, environments.LocalEnvironment(), RunMode)
	require.NoError(t, err)
	require.NoError(t, reader.Load(t.Context(), resources.LocalEnvironment()))
	grants, delivered := groupValue(reader.Configurations(), "edge", "SOLUTION_APP_GRANTS")
	require.True(t, delivered)
	require.Equal(t, appGrants, grants)
	raw, delivered := groupValue(reader.Configurations(), "edge-routes", "ROUTES")
	require.True(t, delivered)
	require.JSONEq(t, `{"schema":"codefly.dev/edge-routes/v1","modules":[{"audience":"owner","procedures":["/catalog.v1.Service/ListItems"]}],
"appAccess":"team-grants/v1","app":{"solution":"sample","name":"viewer","title":"Example","actions":[
{"label":"Items","operation":"item.list","call":{"audience":"owner","binding":"items","procedure":"/catalog.v1.Service/ListItems","input":"empty","scopes":["owner.things:read"]}},
{"label":"Save","operation":"item.save"}]}}`, raw)
}

// None of these edits changes the hop catalog or the composition's roots.
func TestEdgeAppRefreshRequiresRestart(t *testing.T) {
	const edge = "configurations/local/edge.env"
	const selected = appWiring + appSelection + appGrantLine
	const view = "modules/sample/apps/viewer/ui/view.json"
	for _, tc := range []struct{ name, path, before, after string }{
		{"remove grant", edge, selected, appWiring + appSelection + "SOLUTION_APP_GRANTS=[]\n"},
		{"select app", edge, appWiring, selected},
		{"return to ordinary", edge, selected, appWiring},
		{"drop projected action", view, appView, `{"title":"Example","actions":[{"label":"Items","operation":"item.list"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ws := appWorkspace(t, false)
			writeComposedWorkspaceFile(t, ws.Dir(), tc.path, tc.before)
			env := environments.LocalEnvironment()
			flow, err := NewFlow(ctx, ws, nil, nil, env, RunMode)
			require.NoError(t, err)
			defer flow.Stop()
			require.NoError(t, flow.ConfigurationManager.Load(ctx, env.Runtime()))
			require.NoError(t, flow.CheckRoutingSnapshot(ctx, ws))

			writeComposedWorkspaceFile(t, ws.Dir(), tc.path, tc.after)
			for _, err := range []error{flow.CheckRoutingSnapshot(ctx, ws), flow.ConfigurationManager.Load(ctx, env.Runtime())} {
				require.ErrorContains(t, err, "stop and restart")
				require.NotContains(t, err.Error(), "staff")
			}
			writeComposedWorkspaceFile(t, ws.Dir(), tc.path, tc.before)
			require.NoError(t, flow.CheckRoutingSnapshot(ctx, ws))
			require.NoError(t, flow.ConfigurationManager.Load(ctx, env.Runtime()))
		})
	}
}

func TestEdgeAppFirstLoadChecksEffectiveGrants(t *testing.T) {
	ctx := t.Context()
	ws := appWorkspace(t, false)
	encoded, err := resources.EncodeWorkspaceConfigurationOverrides([]resources.WorkspaceConfigurationOverride{
		{Name: "edge", Key: "SOLUTION_APP_GRANTS", Value: "[]"},
	})
	require.NoError(t, err)
	t.Setenv(resources.WorkspaceConfigurationOverridesEnvironment, encoded)
	env := environments.LocalEnvironment()
	flow, err := NewFlow(ctx, ws, nil, nil, env, RunMode)
	require.NoError(t, err)
	defer flow.Stop()

	// Removing the override between planning and delivery exposes the root grant.
	t.Setenv(resources.WorkspaceConfigurationOverridesEnvironment, "")
	require.ErrorContains(t, flow.ConfigurationManager.Load(ctx, env.Runtime()), "stop and restart")
	t.Setenv(resources.WorkspaceConfigurationOverridesEnvironment, encoded)
	writeComposedWorkspaceFile(t, ws.Dir(), "configurations/local/edge.env", appWiring+appSelection)
	require.NoError(t, flow.CheckRoutingSnapshot(ctx, ws))
	require.NoError(t, flow.ConfigurationManager.Load(ctx, env.Runtime()))
}

func TestOrdinaryEdgeRefreshKeepsHopBoundary(t *testing.T) {
	ctx := t.Context()
	ws := appWorkspace(t, false)
	const edge = "configurations/local/edge.env"
	writeComposedWorkspaceFile(t, ws.Dir(), edge, appWiring)
	env := environments.LocalEnvironment()
	flow, err := NewFlow(ctx, ws, nil, nil, env, RunMode)
	require.NoError(t, err)
	defer flow.Stop()
	require.NoError(t, flow.ConfigurationManager.Load(ctx, env.Runtime()))
	// With no selected app, a mount edit alone has never frozen the edge table.
	writeComposedWorkspaceFile(t, ws.Dir(), edge, "MODULES=sample\n")
	require.NoError(t, flow.CheckRoutingSnapshot(ctx, ws))
	require.NoError(t, flow.ConfigurationManager.Load(ctx, env.Runtime()))
}

func TestEdgeAppKeepsViewTextLiteral(t *testing.T) {
	ws := appWorkspace(t, false)
	const title = "${endpoint:owner/catalog/connect}"
	writeComposedWorkspaceFile(t, ws.Dir(), "modules/sample/apps/viewer/ui/view.json",
		`{"title":"`+title+`","actions":[{"label":"Items","operation":"item.list"}]}`)
	raw, err := edgeRoutesOf(t, ws, appConfigs("sample/viewer"))
	require.NoError(t, err)
	require.NotContains(t, raw, "${endpoint:")
	var routes edgeRoutes
	require.NoError(t, json.Unmarshal([]byte(raw), &routes))
	require.NotNil(t, routes.App)
	require.Equal(t, title, routes.App.Title)
}

func appConfigs(selected string) []*basev1.Configuration {
	configs := mounted("sample,owner", "owner")
	edge := configs[0].Infos[0]
	edge.ConfigurationValues = append(edge.ConfigurationValues,
		&basev1.ConfigurationValue{Key: "SOLUTION_APP", Value: selected},
		&basev1.ConfigurationValue{Key: "OWNER_CONNECT", Value: "${endpoint:authority/hop/http}"},
		&basev1.ConfigurationValue{Key: "SOLUTION_APP_GRANTS", Value: appGrants},
	)
	configs[0].Infos = append(configs[0].Infos, &basev1.ConfigurationInformation{Name: "catalog", ConfigurationValues: []*basev1.ConfigurationValue{
		{Key: "ITEMS_AUDIENCE", Value: "owner"}, {Key: "ITEMS_BINDING", Value: "items"},
	}})
	return configs
}

func TestEdgeAppRejectsInvalidSelection(t *testing.T) {
	ws := appWorkspace(t, false)
	for _, selected := range []string{"", "sample", "sample/viewer/extra", "sample/..", "sample/viewer,other", "missing/viewer", "owner/viewer", "sample/absent"} {
		_, err := edgeRoutesOf(t, ws, appConfigs(selected))
		require.ErrorContains(t, err, "edge/SOLUTION_APP", selected)
	}
	configs := appConfigs("sample/viewer")
	edge := configs[0].Infos[0]
	edge.ConfigurationValues = append(edge.ConfigurationValues, &basev1.ConfigurationValue{Key: "SOLUTION_APP", Value: "sample/other"})
	_, err := edgeRoutesOf(t, ws, configs)
	require.ErrorContains(t, err, "exactly one")
}

func TestEdgeAppRequiresOwnerAwareContract(t *testing.T) {
	ws := appWorkspace(t, false)
	const path = "modules/sample/module.contract.codefly.yaml"
	raw, err := os.ReadFile(filepath.Join(ws.Dir(), path))
	require.NoError(t, err)
	writeComposedWorkspaceFile(t, ws.Dir(), path, strings.Replace(string(raw), "owner_aware: true", "owner_aware: false", 1))
	_, err = edgeRoutesOf(t, ws, appConfigs("sample/viewer"))
	require.ErrorContains(t, err, "owner-aware")
}

func TestEdgeAppRejectsUnsafeCalls(t *testing.T) {
	ws := appWorkspace(t, false)
	for _, tc := range []struct{ from, to, want string }{
		{"binding: items", "binding: other", "calls.invoke"},
		{"ListItems", "GetItem", "calls.invoke"},
		{"owner.things:read", "owner.things:list", "published policy"},
		{"audience: owner", "audience: another", "does not address"},
	} {
		writeComposedWorkspaceFile(t, ws.Dir(), "modules/sample/solution.app-bindings.codefly.yaml", strings.Replace(appBinding, tc.from, tc.to, 1))
		_, err := edgeRoutesOf(t, ws, appConfigs("sample/viewer"))
		require.ErrorContains(t, err, tc.want)
	}
	writeComposedWorkspaceFile(t, ws.Dir(), "modules/sample/solution.app-bindings.codefly.yaml", appBinding)
	for _, tc := range []struct {
		group, key  int
		value, want string
	}{
		{0, 0, "sample", "published Connect"},
		{1, 0, "", "published Connect"},
		{0, 2, "", "edge/OWNER_CONNECT"},
		{0, 2, "untrusted", "edge/OWNER_CONNECT"},
		{0, 2, "${endpoint:owner/catalog/connect}", "edge/OWNER_CONNECT"},
		{0, 2, "${endpoint:authority/hop/admin}", "edge/OWNER_CONNECT"},
		{0, 2, "${endpoint:authority/hop/http}/extra", "edge/OWNER_CONNECT"},
		{2, 0, "another", "belongs to"},
		{2, 1, "other", "binding key"},
	} {
		configs := appConfigs("sample/viewer")
		configs[0].Infos[tc.group].ConfigurationValues[tc.key].Value = tc.value
		_, err := edgeRoutesOf(t, ws, configs)
		require.ErrorContains(t, err, tc.want)
	}
	_, err := edgeRoutesOf(t, appWorkspace(t, true), appConfigs("sample/viewer"))
	require.ErrorContains(t, err, "unary")
}

func TestEdgeAppSelectionIsLocalAndOperatorOwned(t *testing.T) {
	ws := appWorkspace(t, false)
	load := func(env *environments.Environment, mode Mode) error {
		_, _, err := workspaceConfigurationsForMode(t.Context(), ws, env, mode)
		return err
	}
	for _, mode := range []Mode{DeployMode, SnapshotMode, TestMode, ""} {
		require.ErrorContains(t, load(environments.LocalEnvironment(), mode), "native local run")
	}
	for _, env := range []*environments.Environment{
		{Name: "staging", ConfigurationProfile: "local"},
		{Name: "local-production", ConfigurationProfile: "local", Class: "production"},
		{Name: "local-production", ConfigurationProfile: "local"},
		{Name: "local", Class: "production"},
		{Name: "local", Cluster: &environments.EnvironmentCluster{Kind: "eks"}},
	} {
		require.ErrorContains(t, load(env, RunMode), "native local run")
	}
	_, _, err := WorkspaceConfigurationsForChecking(t.Context(), ws, environments.LocalEnvironment())
	require.ErrorContains(t, err, "native local run")
}

func TestEdgeAppRequiresPublicPair(t *testing.T) {
	ws := appWorkspace(t, false)
	for _, tc := range []struct {
		name, root, key string
	}{
		{"missing grants", appSelection, "SOLUTION_APP_GRANTS"},
		{"orphan grants", appGrantLine, "SOLUTION_APP"},
		{"blank grants", appSelection + "SOLUTION_APP_GRANTS=  \n", "SOLUTION_APP_GRANTS"},
		{"blank app", appGrantLine + "SOLUTION_APP= \n", "SOLUTION_APP"},
		{"duplicate grants", appSelection + appGrantLine + "solution-app-grants=[]\n", "SOLUTION_APP_GRANTS"},
		{"duplicate app", appGrantLine + appSelection + appSelection, "SOLUTION_APP"},
		{"indirect grants", appSelection + "SOLUTION_APP_GRANTS=${endpoint:authority/hop/http}\n", "SOLUTION_APP_GRANTS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeComposedWorkspaceFile(t, ws.Dir(), "configurations/local/edge.env", appWiring+tc.root)
			_, _, err := workspaceConfigurationsForMode(t.Context(), ws, environments.LocalEnvironment(), RunMode)
			require.ErrorContains(t, err, "edge/"+tc.key)
		})
	}
}

func TestEdgeAppChecksEachOperatorSource(t *testing.T) {
	ws := appWorkspace(t, false)
	writeComposedWorkspaceFile(t, ws.Dir(), "modules/sample/workspace.codefly.yaml", "name: sample\n")
	writeComposedWorkspaceFile(t, ws.Dir(), "modules/sample/configurations/local/edge.env", appWiring+appSelection+appGrantLine)
	app := resources.WorkspaceConfigurationOverride{Name: "edge", Key: "SOLUTION_APP", Value: "sample/viewer"}
	grants := resources.WorkspaceConfigurationOverride{Name: "edge", Key: "SOLUTION_APP_GRANTS", Value: appGrants}
	for _, tc := range []struct {
		name, root string
		override   resources.WorkspaceConfigurationOverride
		want       string
	}{
		{"root app", appSelection, resources.WorkspaceConfigurationOverride{}, "edge/SOLUTION_APP_GRANTS must be selected by the operator"},
		{"root grants", appGrantLine, resources.WorkspaceConfigurationOverride{}, "edge/SOLUTION_APP must be selected by the operator"},
		{"override app", "", app, "edge/SOLUTION_APP_GRANTS must be selected by the operator"},
		{"override grants", "", grants, "edge/SOLUTION_APP must be selected by the operator"},
		{"split app", appGrantLine, app, ""},
		{"split grants", appSelection, grants, ""},
		{"secret app", appGrantLine, resources.WorkspaceConfigurationOverride{Name: "edge", Key: app.Key, Value: "private", Secret: true}, "edge/SOLUTION_APP"},
		{"secret grants", appSelection, resources.WorkspaceConfigurationOverride{Name: "edge", Key: grants.Key, Value: "private", Secret: true}, "edge/SOLUTION_APP_GRANTS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeComposedWorkspaceFile(t, ws.Dir(), "configurations/local/edge.env", appWiring+tc.root)
			if tc.override.Key != "" {
				encoded, err := resources.EncodeWorkspaceConfigurationOverrides([]resources.WorkspaceConfigurationOverride{tc.override})
				require.NoError(t, err)
				t.Setenv(resources.WorkspaceConfigurationOverridesEnvironment, encoded)
			}
			_, _, err := workspaceConfigurationsForMode(t.Context(), ws, environments.LocalEnvironment(), RunMode)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
				require.NotContains(t, err.Error(), "private")
			}
		})
	}
}

func TestEdgeAppDeliversOperatorOverrides(t *testing.T) {
	ws := appWorkspace(t, false)
	writeComposedWorkspaceFile(t, ws.Dir(), "configurations/local/edge.env", appWiring)
	// Only edge parses the grants. Even invalid JSON reaches it unchanged.
	const opaque = "  invalid json  "
	encoded, err := resources.EncodeWorkspaceConfigurationOverrides([]resources.WorkspaceConfigurationOverride{
		{Name: "edge", Key: "SOLUTION_APP", Value: "sample/viewer"},
		{Name: "edge", Key: "SOLUTION_APP_GRANTS", Value: opaque},
	})
	require.NoError(t, err)
	t.Setenv(resources.WorkspaceConfigurationOverridesEnvironment, encoded)
	env := environments.LocalEnvironment()
	flow, err := NewFlow(t.Context(), ws, nil, nil, env, RunMode)
	require.NoError(t, err)
	defer flow.Stop()
	require.NoError(t, flow.ConfigurationManager.Load(t.Context(), env.Runtime()))
	require.NoError(t, flow.CheckRoutingSnapshot(t.Context(), ws))
	edge, err := loadService(t.Context(), t, ws, "authority", "edge")
	require.NoError(t, err)
	hop := endpointMapping("authority", "hop", "http", "http", "private", nativeInstance(t.Name()))
	configs, err := flow.world.workspaceConfigurationsFor(t.Context(), edge, []*basev1.NetworkMapping{hop}, resources.NewNativeNetworkAccess())
	require.NoError(t, err)
	value, delivered := groupValue(configs, "edge", "SOLUTION_APP_GRANTS")
	require.True(t, delivered)
	require.Equal(t, opaque, value)
	raw, delivered := groupValue(configs, "edge-routes", "ROUTES")
	require.NotContains(t, raw, "invalid json")
	require.True(t, delivered)
	require.Contains(t, raw, `"name":"viewer"`)
}

func TestEdgeAppRequiresEdgeGroupOnRouteReader(t *testing.T) {
	ws := appWorkspace(t, false)
	writeComposedWorkspaceFile(t, ws.Dir(), "modules/authority/services/edge/service.codefly.yaml",
		"name: edge\nversion: 0.0.0\nagent: {kind: runtime::service, name: go-grpc, version: 0.0.16, publisher: codefly.ai}\nworkspace-configuration-dependencies: [edge-routes]\n")
	_, err := edgeRoutesOf(t, ws, appConfigs("sample/viewer"))
	require.ErrorContains(t, err, "declare both edge and edge-routes")
	raw, err := edgeRoutesOf(t, ws, mounted("sample,owner", "owner"))
	require.NoError(t, err)
	require.NotContains(t, raw, `"app"`)
}

func TestEdgeAppRequiresOneActualHop(t *testing.T) {
	ws := appWorkspace(t, false)
	const path = "modules/authority/services/hop/service.codefly.yaml"
	const service = "name: hop\nversion: 0.0.0\nagent: {kind: runtime::service, name: go-grpc, version: 0.0.16, publisher: codefly.ai}\n"
	for _, tc := range []struct{ declaration, want string }{
		{"endpoints: [{name: http, api: http}]", "no service declares hop-routes"},
		{"workspace-configuration-dependencies: [hop-routes]\nendpoints: [{name: http, api: grpc}]", "http listener"},
	} {
		writeComposedWorkspaceFile(t, ws.Dir(), path, service+tc.declaration+"\n")
		_, err := edgeRoutesOf(t, ws, appConfigs("sample/viewer"))
		require.ErrorContains(t, err, tc.want)
	}
}

func TestEdgeAppBindingCeilingIncludesCarries(t *testing.T) {
	ws := appWorkspace(t, false)
	owner, err := ws.LoadModuleFromName(t.Context(), "owner")
	require.NoError(t, err)
	methods := make(appMethods)
	_, _, err = publishedEndpoints(t.Context(), owner, methods.observe("owner"))
	require.NoError(t, err)
	const procedure = "/catalog.v1.Service/ListItems"
	ceiling, err := methods.Requires("owner", procedure)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"owner.things:read", "owner.things:read_content"}, ceiling)
	policy := methods[procedure][0].policy
	require.NoError(t, checkAppScopes(policy, []string{"owner.things:read"}))
	require.Error(t, checkAppScopes(policy, ceiling))
	require.Error(t, checkAppScopes(policy, nil))
}
