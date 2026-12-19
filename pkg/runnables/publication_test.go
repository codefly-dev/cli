package runnables_test

import (
	"testing"

	"github.com/codefly-dev/cli/pkg/runnables"
	"github.com/codefly-dev/cli/pkg/runnables/runnablestest"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	corerunnable "github.com/codefly-dev/core/runnable"
	"github.com/stretchr/testify/require"
)

func TestOwnerPublicationAndAgentSelection(t *testing.T) {
	service := &resources.Service{Name: "worker", WorkspaceConfigurationDependencies: []string{runnables.RunnableBindingsGroup, runnables.RuntimeExecutionGroup}}
	service.WithModule("assistant")
	raw := runnablestest.Prepared(t, "apply_text", "")
	binding, err := corerunnable.DecodePrepared([]byte(raw))
	require.NoError(t, err)
	binding.ToolPublished = false
	private, err := corerunnable.EncodePrepared(binding)
	require.NoError(t, err)
	offers := &basev1.ConfigurationValue{Key: "ASSISTANT", Value: "[]"}
	delivered := []*basev1.Configuration{{Infos: []*basev1.ConfigurationInformation{
		{Name: runnables.RunnableBindingsGroup, ConfigurationValues: []*basev1.ConfigurationValue{{Key: "WORKFLOW", Value: string(private)}, {Key: "APPLY_TEXT", Value: raw}, {Key: "SECOND", Value: raw}}},
		{Name: runnables.OfferedToolsGroup, ConfigurationValues: []*basev1.ConfigurationValue{offers}},
		{Name: runnables.RuntimeExecutionGroup, ConfigurationValues: []*basev1.ConfigurationValue{{Key: "INSTALLATION_JSON", Value: `{"contract":"runtime.installation/v1","bindings":[{"prepared":"WORKFLOW"}]}`}}},
	}}}
	installation, err := runnables.ResolveInstallation(service, delivered)
	require.NoError(t, err)
	require.True(t, installation.Keys.Includes("WORKFLOW"))
	require.Equal(t, []runnables.AgentTool{}, installation.Tools)
	require.True(t, installation.OffersDeclared)
	offers.Key = "ANOTHER_CONSUMER"
	omitted, err := runnables.ResolveInstallation(service, delivered)
	require.NoError(t, err)
	require.False(t, omitted.OffersDeclared)
	require.Empty(t, omitted.Tools)
	require.Equal(t, installation.Keys, omitted.Keys)
	offers.Key = "ASSISTANT"
	offers.Value = `["workflow"]`
	_, err = runnables.PreparedConfigurationsFor(service, delivered)
	require.ErrorIs(t, err, corerunnable.ErrNotATool)
	offers.Value = `["apply-text"]`
	installation, err = runnables.ResolveInstallation(service, delivered)
	require.NoError(t, err)
	require.Equal(t, []runnables.AgentTool{{
		Binding: "APPLY_TEXT", Name: "apply_text", Audience: "documents.ingestion",
		Scopes: []runnables.KindScope{{ResourceKind: "documents", Actions: []string{"write"}}},
	}}, installation.Tools)
	require.True(t, installation.Keys.Includes("WORKFLOW"))
	require.True(t, installation.Keys.Includes("APPLY_TEXT"))
	offers.Value = `["APPLY_TEXT","SECOND"]`
	_, err = runnables.ResolveInstallation(service, delivered)
	require.ErrorContains(t, err, "duplicate tool name")
	offers.Value = `["APPLY_TEXT","apply-text"]`
	_, err = runnables.ResolveInstallation(service, delivered)
	require.ErrorContains(t, err, "repeats binding")
}

func TestResolvedToolsUseCatalogKeysAndStablePermissions(t *testing.T) {
	service := &resources.Service{Name: "worker", WorkspaceConfigurationDependencies: []string{runnables.RunnableBindingsGroup, runnables.RuntimeExecutionGroup}}
	service.WithModule("assistant")
	binding, err := corerunnable.DecodePrepared([]byte(runnablestest.Prepared(t, "apply_text", "")))
	require.NoError(t, err)
	binding.Policy.InvokeScopes = []*basev1.WorkScopeV1{
		{ResourceKind: "documents", Actions: []string{"write", "read"}, ResourceIds: []string{"doc-1"}},
		{ResourceKind: "accounts", Actions: []string{"read"}},
	}
	binding.Policy.LookupScopes = []*basev1.WorkScopeV1{{ResourceKind: "documents", Actions: []string{"read"}, ResourceIds: []string{"doc-1"}}}
	raw, err := corerunnable.EncodePrepared(binding)
	require.NoError(t, err)
	offers := &basev1.ConfigurationValue{Key: "ASSISTANT", Value: `["UPDATE","apply-text"]`}
	catalog := &basev1.ConfigurationInformation{Name: runnables.RunnableBindingsGroup, ConfigurationValues: []*basev1.ConfigurationValue{
		{Key: "UPDATE", Value: runnablestest.Prepared(t, "update", "")},
		{Key: "APPLY_TEXT", Value: string(raw)},
	}}
	delivered := []*basev1.Configuration{{Infos: []*basev1.ConfigurationInformation{
		catalog,
		{Name: runnables.OfferedToolsGroup, ConfigurationValues: []*basev1.ConfigurationValue{offers}},
		{Name: runnables.RuntimeExecutionGroup, ConfigurationValues: []*basev1.ConfigurationValue{{Key: "INSTALLATION_JSON", Value: `{"contract":"runtime.installation/v1","bindings":[{"prepared":"APPLY_TEXT"}]}`}}},
	}}}
	got, err := runnables.ResolveInstallation(service, delivered)
	require.NoError(t, err)
	require.Equal(t, runnables.PreparedSelection{"UPDATE": true, "APPLY_TEXT": true}, got.Keys)
	require.Len(t, got.Tools, 2)
	require.Equal(t, "apply_text", got.Tools[0].Name)
	require.Equal(t, []runnables.KindScope{
		{ResourceKind: "accounts", Actions: []string{"read"}},
		{ResourceKind: "documents", Actions: []string{"read", "write"}},
	}, got.Tools[0].Scopes)

	offers.Value = `["APPLY_TEXT","update"]`
	catalog.ConfigurationValues[0], catalog.ConfigurationValues[1] = catalog.ConfigurationValues[1], catalog.ConfigurationValues[0]
	again, err := runnables.ResolveInstallation(service, delivered)
	require.NoError(t, err)
	require.Equal(t, got, again)

	catalog.ConfigurationValues = append(catalog.ConfigurationValues, &basev1.ConfigurationValue{Key: "apply-text", Value: string(raw)})
	_, err = runnables.ResolveInstallation(service, delivered)
	require.ErrorContains(t, err, "ambiguous operation")
}

func TestKindScopesDoNotChangePreparedPolicy(t *testing.T) {
	scope := &basev1.WorkScopeV1{ResourceKind: "documents", Actions: []string{"write", "read"}, ResourceIds: []string{"doc-1"}}
	permissions := runnables.KindScopes([]*basev1.WorkScopeV1{scope})
	require.Equal(t, []string{"read", "write"}, permissions[0].Actions)
	permissions[0].Actions[0] = "changed"
	require.Equal(t, []string{"write", "read"}, scope.Actions)
}

func TestAmbiguousConsumerOfferIsRefused(t *testing.T) {
	service := &resources.Service{Name: "worker", WorkspaceConfigurationDependencies: []string{runnables.RunnableBindingsGroup}}
	service.WithModule("my-agent")
	delivered := []*basev1.Configuration{{Infos: []*basev1.ConfigurationInformation{
		{Name: runnables.RunnableBindingsGroup, ConfigurationValues: []*basev1.ConfigurationValue{{Key: "APPLY", Value: runnablestest.Prepared(t, "apply", "")}}},
		{Name: runnables.OfferedToolsGroup, ConfigurationValues: []*basev1.ConfigurationValue{{Key: "MY_AGENT", Value: "[]"}, {Key: "my-agent", Value: `["APPLY"]`}}},
	}}}
	_, err := runnables.ResolveInstallation(service, delivered)
	require.ErrorContains(t, err, "multiple offers")
}

func TestWorkflowOwnerMetadataIsNotAnInstallation(t *testing.T) {
	service := &resources.Service{Name: "runtime-worker", WorkspaceConfigurationDependencies: []string{runnables.RunnableBindingsGroup}}
	service.WithModule("documents")
	b, err := corerunnable.DecodePrepared([]byte(runnablestest.Prepared(t, "apply", "")))
	require.NoError(t, err)
	b.ToolPublished = false
	raw, err := corerunnable.EncodePrepared(b)
	require.NoError(t, err)
	owner := &basev1.ConfigurationValue{Key: "DOCUMENTS__APPLY", Value: string(raw)}
	group := &basev1.ConfigurationInformation{Name: runnables.RunnableBindingsGroup, ConfigurationValues: []*basev1.ConfigurationValue{owner}}
	delivered := []*basev1.Configuration{{Infos: []*basev1.ConfigurationInformation{group}}}
	project := func() []*basev1.ConfigurationValue {
		selected, err := runnables.PreparedConfigurationsFor(service, delivered)
		require.NoError(t, err)
		installed, err := runnables.ResolveInstallation(service, selected)
		require.NoError(t, err)
		require.Empty(t, installed.Keys)
		require.Empty(t, installed.Tools)
		return selected[0].Infos[0].ConfigurationValues
	}
	require.Len(t, project(), 1)
	service.Name = "another"
	require.Empty(t, project())
	service.Name = "runtime-worker"
	service.WithModule("other")
	require.Empty(t, project())
	service.WithModule("documents")
	owner.Secret = true
	require.Empty(t, project())
	owner.Secret = false
	service.WorkspaceConfigurationDependencies = nil
	require.Empty(t, project())
}
