package orchestration

import (
	"testing"

	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/core/architecture"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

func yamlScalar(value string) resources.YAMLValue {
	return resources.YAMLValue{Node: yaml.Node{Kind: yaml.ScalarNode, Value: value}}
}

// storeWorkspace composes one module whose store is depended on by a service at
// run time, by one only at schema (build) time, and not at all by a third.
func storeWorkspace(t *testing.T) *World {
	t.Helper()
	files := map[string]string{
		"workspace.codefly.yaml":              "name: platform\nlayout: modules\nmodules:\n  - name: records\n",
		"modules/records/module.codefly.yaml": "name: records\nservices:\n  - name: store\n  - name: records\n  - name: codegen\n  - name: bystander\n",
	}
	edges := map[string]string{
		"records": "service-dependencies:\n  - name: store\n    kind: runtime\n",
		"codegen": "service-dependencies:\n  - name: store\n    kind: schema\n",
	}
	for _, name := range []string{"store", "records", "codegen", "bystander"} {
		files["modules/records/services/"+name+"/service.codefly.yaml"] = "name: " + name + "\nversion: 0.0.0\nagent:\n  kind: codefly:service\n  publisher: codefly.dev\n  name: missing-peer\n  version: 0.0.1\n" + edges[name]
	}
	workspace := writeTempWorkspace(t, files)
	dependencies, err := architecture.NewServiceDependencies(t.Context(), workspace)
	require.NoError(t, err)
	return &World{Workspace: workspace, Dependencies: dependencies}
}

func managedStoreEnvironment() *environments.Environment {
	return &environments.Environment{
		Name: "aurora",
		ManagedServices: map[string]environments.EnvironmentManagedService{
			"records/store": {Kind: "postgres", ExternalName: "10.87.0.7", Port: 5432, Carried: environments.Carried{
				"auth-mode":                yamlScalar("external-identity"),
				"instance-connection-name": yamlScalar("northwind-aurora-data:us-east1:northwind-aurora-shared"),
			}},
		},
		ServiceIdentity: &environments.EnvironmentServiceIdentity{Services: map[string]environments.EnvironmentWorkloadIdentity{
			"records/store":   {Principal: "northwind-aurora-db-store@northwind-aurora-data.iam.gserviceaccount.com"},
			"records/records": {Principal: "northwind-aurora-b641b7@northwind-aurora-data.iam.gserviceaccount.com"},
		}},
	}
}

func declarationValues(t *testing.T, configuration *basev1.Configuration, name string) map[string]string {
	t.Helper()
	var found *basev1.ConfigurationInformation
	for _, information := range configuration.GetInfos() {
		if information.GetName() == name {
			require.Nil(t, found, "%s declared twice", name)
			found = information
		}
	}
	require.NotNil(t, found, "no %s information", name)
	values := map[string]string{}
	for _, value := range found.GetConfigurationValues() {
		require.False(t, value.GetSecret(), "%s is not a secret", value.GetKey())
		values[value.GetKey()] = value.GetValue()
	}
	return values
}

// A managed store's agent is told the entry's values, under the names it reads
// them by, who its bootstrap Job logs in as, and who reaches the instance at
// run time — and only at run time: a schema-time dependent generates code, it
// never opens the connection, and a service with no edge is nobody's principal.
func TestManagedStoreAgentIsHandedTheEnvironmentsDeclaration(t *testing.T) {
	ctx := t.Context()
	world := storeWorkspace(t)
	world.Env = managedStoreEnvironment()
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	own := &basev1.Configuration{Origin: "records/store", Infos: []*basev1.ConfigurationInformation{{Name: "postgres"}}}
	original := proto.CloneOf(own)

	declared, err := withEnvironmentServiceDeclaration(ctx, own, store, postgresAgent(), world)
	require.NoError(t, err)
	require.True(t, proto.Equal(original, own), "the service's own configuration was widened")
	require.Len(t, declared.GetInfos(), 2)
	require.Equal(t, map[string]string{
		"login-mode":         "external-identity",
		"instance":           "northwind-aurora-data:us-east1:northwind-aurora-shared",
		"owner-principal":    "northwind-aurora-db-store@northwind-aurora-data.iam.gserviceaccount.com",
		"runtime-principals": "northwind-aurora-b641b7@northwind-aurora-data.iam.gserviceaccount.com",
	}, declarationValues(t, declared, ManagedServiceInformation))
	for _, value := range declared.GetInfos()[1].GetConfigurationValues() {
		require.False(t, resources.IsSensitiveKey(value.GetKey()), "%s reads as a credential and would be refused by a restricted render", value.GetKey())
	}

	// A consumer with no identity of its own takes the one the managed service
	// declares for its consumers, the way the render's pods do.
	world.Env.ServiceIdentity.Services = map[string]environments.EnvironmentWorkloadIdentity{"records/store": {Principal: "owner@northwind-aurora-data.iam.gserviceaccount.com"}}
	consumers := world.Env.ManagedServices["records/store"]
	consumers.Identity = &environments.EnvironmentWorkloadIdentity{Principal: "consumers@northwind-aurora-data.iam.gserviceaccount.com"}
	world.Env.ManagedServices["records/store"] = consumers
	declared, err = withEnvironmentServiceDeclaration(ctx, nil, store, postgresAgent(), world)
	require.NoError(t, err)
	require.Equal(t, "consumers@northwind-aurora-data.iam.gserviceaccount.com", declarationValues(t, declared, ManagedServiceInformation)["runtime-principals"])

	// A service nothing declares gets its configuration back as it was.
	bystander := &resources.ServiceIdentity{Module: "records", Name: "bystander"}
	unchanged, err := withEnvironmentServiceDeclaration(ctx, own, bystander, peerAgent(), world)
	require.NoError(t, err)
	require.Same(t, own, unchanged)
}

// The in-cluster statement is the fact alone, so a store's agent can tell "the
// environment said in-cluster" from "the environment said nothing".
func TestInClusterStoreAgentIsToldSo(t *testing.T) {
	world := storeWorkspace(t)
	world.Env = &environments.Environment{Name: "dev", InClusterServices: []string{"records/store"}}
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	declared, err := withEnvironmentServiceDeclaration(t.Context(), nil, store, postgresAgent(), world)
	require.NoError(t, err)
	require.Equal(t, "records/store", declared.GetOrigin())
	require.Empty(t, declarationValues(t, declared, InClusterServiceInformation))
}

// A managed store whose Job has no identity, or whose runtime consumer has
// none, is refused here by name — not discovered as a Job that cannot log in.
func TestManagedStoreWithoutAnIdentityIsRefusedByName(t *testing.T) {
	ctx := t.Context()
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}

	world := storeWorkspace(t)
	world.Env = managedStoreEnvironment()
	delete(world.Env.ServiceIdentity.Services, "records/store")
	_, err := withEnvironmentServiceDeclaration(ctx, nil, store, postgresAgent(), world)
	require.ErrorContains(t, err, "declares no service-identity for it")
	require.ErrorContains(t, err, "records/store")

	world = storeWorkspace(t)
	world.Env = managedStoreEnvironment()
	delete(world.Env.ServiceIdentity.Services, "records/records")
	_, err = withEnvironmentServiceDeclaration(ctx, nil, store, postgresAgent(), world)
	require.ErrorContains(t, err, "records/records depends on managed service records/store at run time but declares no identity")

	// A password-mode managed service names no principal: the identities are
	// the cloud's business only when the workload authenticates as itself.
	world = storeWorkspace(t)
	world.Env = managedStoreEnvironment()
	entry := world.Env.ManagedServices["records/store"]
	entry.Carried = environments.Carried{"auth-mode": yamlScalar("password")}
	world.Env.ManagedServices["records/store"] = entry
	world.Env.ServiceIdentity = nil
	declared, err := withEnvironmentServiceDeclaration(ctx, nil, store, postgresAgent(), world)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"login-mode": "password"}, declarationValues(t, declared, ManagedServiceInformation))
}

func yamlSequence(values ...string) resources.YAMLValue {
	node := yaml.Node{Kind: yaml.SequenceNode}
	for _, value := range values {
		node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: value})
	}
	return resources.YAMLValue{Node: node}
}

const readerPrincipal = "northwind-aurora-reader@northwind-aurora-data.iam.gserviceaccount.com"

// An entry naming read-only principals asks the agent for the scoped login
// mode, hands it those principals, and lists them among the runtime principals
// as the agent requires; the owner and the dependents are declared as before.
func TestManagedStoreReadOnlyPrincipalsAreDeclaredToTheAgent(t *testing.T) {
	ctx := t.Context()
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	world := storeWorkspace(t)
	world.Env = managedStoreEnvironment()
	entry := world.Env.ManagedServices["records/store"]
	entry.Carried[environments.ManagedReadOnlyPrincipalsKey] = yamlSequence(readerPrincipal)
	world.Env.ManagedServices["records/store"] = entry

	declared, err := withEnvironmentServiceDeclaration(ctx, nil, store, postgresAgent(), world)
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"login-mode":           "external-identity-scoped",
		"instance":             "northwind-aurora-data:us-east1:northwind-aurora-shared",
		"owner-principal":      "northwind-aurora-db-store@northwind-aurora-data.iam.gserviceaccount.com",
		"runtime-principals":   "northwind-aurora-b641b7@northwind-aurora-data.iam.gserviceaccount.com," + readerPrincipal,
		"read-only-principals": readerPrincipal,
	}, declarationValues(t, declared, ManagedServiceInformation))
	require.False(t, resources.IsSensitiveKey("read-only-principals"), "a restricted render would refuse the key")
	// The entry itself is untouched: its auth-mode is still the CLI's.
	require.Equal(t, "external-identity", world.Env.ManagedServices["records/store"].Carried["auth-mode"].Value)

	// A reader that is already a dependent's identity is listed once, and
	// several readers are distinct and sorted.
	entry.Carried[environments.ManagedReadOnlyPrincipalsKey] = yamlSequence(readerPrincipal, "northwind-aurora-b641b7@northwind-aurora-data.iam.gserviceaccount.com")
	declared, err = withEnvironmentServiceDeclaration(ctx, nil, store, postgresAgent(), world)
	require.NoError(t, err)
	values := declarationValues(t, declared, ManagedServiceInformation)
	require.Equal(t, "northwind-aurora-b641b7@northwind-aurora-data.iam.gserviceaccount.com,"+readerPrincipal, values["runtime-principals"])
	require.Equal(t, values["runtime-principals"], values["read-only-principals"])
}

// An entry without the key is declared exactly as before the key existed: the
// same values in the same order, and no scoped mode.
func TestManagedStoreWithoutReadOnlyPrincipalsIsDeclaredAsBefore(t *testing.T) {
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	world := storeWorkspace(t)
	world.Env = managedStoreEnvironment()
	declared, err := withEnvironmentServiceDeclaration(t.Context(), nil, store, postgresAgent(), world)
	require.NoError(t, err)
	require.Len(t, declared.GetInfos(), 1)
	var got [][2]string
	for _, value := range declared.GetInfos()[0].GetConfigurationValues() {
		got = append(got, [2]string{value.GetKey(), value.GetValue()})
	}
	require.Equal(t, [][2]string{
		{"login-mode", "external-identity"},
		{"instance", "northwind-aurora-data:us-east1:northwind-aurora-shared"},
		{"owner-principal", "northwind-aurora-db-store@northwind-aurora-data.iam.gserviceaccount.com"},
		{"runtime-principals", "northwind-aurora-b641b7@northwind-aurora-data.iam.gserviceaccount.com"},
	}, got)
}

// A read-only principals declaration the agent could not honour as written is
// refused by name, before anything reaches the agent.
func TestManagedStoreReadOnlyPrincipalsAreRefusedByName(t *testing.T) {
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	for _, tc := range []struct {
		name     string
		readers  resources.YAMLValue
		authMode string
		want     string
	}{
		{"not a list", yamlScalar(readerPrincipal), "external-identity", "read-only-principals is not a list of principals"},
		{"empty", yamlSequence(), "external-identity", "read-only-principals is empty"},
		{"blank", yamlSequence(" "), "external-identity", "which is not a principal"},
		{"comma", yamlSequence("a@x.iam.gserviceaccount.com,b@x.iam.gserviceaccount.com"), "external-identity", "which is not a principal"},
		{"duplicate", yamlSequence(readerPrincipal, " "+readerPrincipal), "external-identity", "names " + readerPrincipal + " twice"},
		{"the owner", yamlSequence("northwind-aurora-db-store@northwind-aurora-data.iam.gserviceaccount.com"), "external-identity", "cannot be a read-only login"},
		{"password mode", yamlSequence(readerPrincipal), "password", `its auth-mode is "password"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := storeWorkspace(t)
			world.Env = managedStoreEnvironment()
			entry := world.Env.ManagedServices["records/store"]
			entry.Carried["auth-mode"] = yamlScalar(tc.authMode)
			entry.Carried[environments.ManagedReadOnlyPrincipalsKey] = tc.readers
			world.Env.ManagedServices["records/store"] = entry
			_, err := withEnvironmentServiceDeclaration(t.Context(), nil, store, postgresAgent(), world)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "records/store")
		})
	}
}

// postgresAgent is the agent that deploys a database server, at the version a
// module might pin; peerAgent is any other service agent.
func postgresAgent() *resources.Agent {
	return &resources.Agent{Kind: resources.ServiceAgent, Publisher: "codefly.dev", Name: "postgres", Version: "0.0.149"}
}

func peerAgent() *resources.Agent {
	return &resources.Agent{Kind: resources.ServiceAgent, Publisher: "codefly.dev", Name: "missing-peer", Version: "0.0.1"}
}

// A store the environment places nowhere is refused by the CLI, by name — the
// service, the environment, its agent and the two blocks one of which would
// declare it — whatever agent version the module pins; a store declared either
// way is rendered and told what was decided.
func TestAStoreTheEnvironmentPlacesNowhereIsRefusedByTheCLI(t *testing.T) {
	ctx := t.Context()
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	own := &basev1.Configuration{Origin: "records/store", Infos: []*basev1.ConfigurationInformation{{Name: "postgres"}}}

	world := storeWorkspace(t)
	world.Env = &environments.Environment{Name: "aurora"}
	_, err := withEnvironmentServiceDeclaration(ctx, own, store, postgresAgent(), world)
	require.Error(t, err)
	for _, named := range []string{"records/store", `environment "aurora"`, "managed-services", "in-cluster-services", "codefly.dev/postgres:0.0.149"} {
		require.ErrorContains(t, err, named)
	}

	// Declared in-cluster: rendered, and told so.
	world.Env = &environments.Environment{Name: "aurora", InClusterServices: []string{"records/store"}}
	declared, err := withEnvironmentServiceDeclaration(ctx, own, store, postgresAgent(), world)
	require.NoError(t, err)
	require.Empty(t, declarationValues(t, declared, InClusterServiceInformation))

	// Declared managed: rendered, and told the entry.
	world.Env = managedStoreEnvironment()
	declared, err = withEnvironmentServiceDeclaration(ctx, own, store, postgresAgent(), world)
	require.NoError(t, err)
	require.Equal(t, "external-identity", declarationValues(t, declared, ManagedServiceInformation)["login-mode"])
}

// The refusal is decided by the agent's reference — publisher, kind and name —
// never by what the service is called: a service named store whose agent
// deploys no server passes undeclared, as does one with no agent known yet,
// and another publisher's agent called postgres is not the one.
func TestAStoreServerAgentIsKnownByItsReferenceNotItsName(t *testing.T) {
	ctx := t.Context()
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	own := &basev1.Configuration{Origin: "records/store"}
	world := storeWorkspace(t)
	world.Env = &environments.Environment{Name: "aurora"}

	for _, agent := range []*resources.Agent{
		peerAgent(),
		nil,
		{Kind: resources.ServiceAgent, Publisher: "someone.else", Name: "postgres", Version: "1.0.0"},
		{Kind: resources.ModuleAgent, Publisher: "codefly.dev", Name: "postgres", Version: "1.0.0"},
	} {
		unchanged, err := withEnvironmentServiceDeclaration(ctx, own, store, agent, world)
		require.NoError(t, err, "%v", agent)
		require.Same(t, own, unchanged)
	}
	for _, version := range []string{"0.0.128", "0.0.149"} {
		require.True(t, deploysAStoreServer(&resources.Agent{Kind: resources.ServiceAgent, Publisher: "codefly.dev", Name: "postgres", Version: version}), version)
	}
}

func TestNamedPrincipalIsSeparateFromRuntimeWriters(t *testing.T) {
	world := storeWorkspace(t)
	world.Env = managedStoreEnvironment()
	entry := world.Env.ManagedServices["records/store"]
	var node yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("control-plane: control@example.com"), &node))
	entry.Carried[environments.ManagedNamedPrincipalsKey] = resources.YAMLValue{Node: *node.Content[0]}
	store := &resources.ServiceIdentity{Module: "records", Name: "store"}
	result, err := withEnvironmentServiceDeclaration(t.Context(), nil, store, postgresAgent(), world)
	require.NoError(t, err)
	values := declarationValues(t, result, ManagedServiceInformation)
	require.Equal(t, "external-identity-named", values["login-mode"])
	require.JSONEq(t, `{"control-plane":"control@example.com"}`, values["named-principals"])
	require.NotContains(t, values["runtime-principals"], "control@example.com")
	for _, collision := range []string{values["owner-principal"], values["runtime-principals"]} {
		require.NoError(t, yaml.Unmarshal([]byte("control-plane: "+collision), &node))
		entry.Carried[environments.ManagedNamedPrincipalsKey] = resources.YAMLValue{Node: *node.Content[0]}
		_, err := withEnvironmentServiceDeclaration(t.Context(), nil, store, postgresAgent(), world)
		require.ErrorContains(t, err, "overlapping named principal")
	}

}
