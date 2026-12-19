package generate

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/runnables"
	"github.com/codefly-dev/core/configurations"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	corerunnable "github.com/codefly-dev/core/runnable"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestToolSelectionReportsDerivationFailuresTogether(t *testing.T) {
	root, dir := saveRunnableFixture(t, t.Context(), descriptorSet(t, ingestionFile(conformingOperation())), "0.1.0")
	t.Chdir(root)
	resetRunnablesFlags(t)
	generate := func() error { return RunnablesCmd.RunE(RunnablesCmd, []string{"documents"}) }
	require.NoError(t, generate())
	before := snapshotTree(t, dir)

	// A recomputed write is a refusal. A default stream would only be a
	// notice if the owner hadn't selected it. A typo has no method at all.
	read := conformingOperation()
	read.Recovery = basev1.RunnableExecution_RECOVERY_RECOMPUTE
	read.LookupMethod, read.LookupScopes = "", nil
	read.InvokeScopes[0].Actions = []string{"read"}
	stream := hopPolicyMethod("StreamText", "documents", "read")
	stream.ServerStreaming = proto.Bool(true)
	file := ingestionFile(read, stream, outOfProfileMethod())
	write := hopPolicyMethod("ApplyText", "documents", "write")
	proto.Merge(file.Service[0].Method[0].Options, write.Options)
	publishContract(t, dir, withHopPolicy(t, descriptorSet(t, file)))
	writeFixtureFile(t, filepath.Join(dir, contractSurfacesConfigFile), []byte(fmt.Sprintf(`schema: %s
tools:
  - method: %s
  - method: %s
  - method: /unknown.Service/Missing
`, contractSurfacesConfigSchema, applyTextMethod, streamMethod)))

	for _, check := range []bool{false, true} {
		runnablesCheck = check
		err := generate()
		require.ErrorContains(t, err, "tools[0]: "+applyTextMethod)
		require.ErrorContains(t, err, "requires or carries non-read permissions")
		require.ErrorContains(t, err, "CountRequest.total")
		require.ErrorContains(t, err, "tools[1]: "+streamMethod)
		require.ErrorContains(t, err, "streams")
		require.ErrorContains(t, err, "tools[2]")
		require.ErrorContains(t, err, "/unknown.Service/Missing")
		if check {
			require.ErrorContains(t, err, "derived runnables differ")
		}
		require.Equal(t, before, snapshotTree(t, dir))
	}
}

func TestOwnerPublishesOneListenerAndCanWithdrawIt(t *testing.T) {
	root, dir := saveRunnableFixture(t, t.Context(), descriptorSet(t, ingestionFile(conformingOperation())), "0.1.0", connectEndpoint())
	publishFixtureConnectEndpoint(t, dir, "connect", nil)
	t.Chdir(root)
	resetRunnablesFlags(t)
	resetRunnableBindingsFlags(t)
	generate := func() error { return RunnablesCmd.RunE(RunnablesCmd, []string{"documents"}) }
	bind := func() error { return RunnableBindingsCmd.RunE(RunnableBindingsCmd, nil) }
	config := func(tools string) {
		writeFixtureFile(t, filepath.Join(dir, contractSurfacesConfigFile), []byte("schema: "+contractSurfacesConfigSchema+"\ntools:"+tools+"\n"))
	}
	target := filepath.Join(root, "configurations", "local", RunnableBindingsGroup+".env")
	require.NoError(t, generate())
	require.NoError(t, bind())
	baseline := readPreparedValues(t, target)
	require.Len(t, baseline, 2)
	for _, raw := range baseline {
		b, err := corerunnable.DecodePrepared([]byte(raw))
		require.NoError(t, err)
		require.NotNil(t, b.Policy.Tool)
		_, err = corerunnable.ToolFromPrepared(b)
		require.ErrorIs(t, err, corerunnable.ErrNotATool)
	}
	const selection = "\n  - method: " + applyTextMethod + "\n    service: runtime-worker\n    endpoint: connect\n    name: apply_text\n    description: Apply text to one document."
	for _, tc := range []struct{ tools, want string }{
		{"\n  - method: " + applyTextMethod, "ambiguous"},
		{"\n  - method: /unknown.Service/Missing", "does not match"},
		{selection + selection, "duplicate selection"},
		{selection + "\n  - method: " + applyTextMethod + "\n    endpoint: grpc\n    name: apply_text", "duplicate tool name"},
		{selection + "\n    effect: read", "field effect"},
		{"\n  - method: " + applyTextMethod + "\n    endpoint: grpc\n    name: 1invalid", "invalid tool name"},
	} {
		config(tc.tools)
		require.ErrorContains(t, generate(), tc.want)
		for _, entry := range readIndex(t, dir).Operations {
			require.Empty(t, entry.PublishedTool)
		}
	}
	config(selection)
	runnablesCheck = true
	require.Error(t, generate())
	runnablesCheck = false
	require.NoError(t, generate())
	runnableBindingsCheck = true
	require.Error(t, bind())
	runnableBindingsCheck = false
	require.NoError(t, bind())
	derived, err := runnables.LoadDerivedOperations(dir)
	require.NoError(t, err)
	require.Len(t, derived, 2)
	values := readPreparedValues(t, target)
	for i := range derived {
		op := &derived[i]
		key := RunnableBindingKey("documents", op.Entry.Name)
		if op.Entry.Endpoint == "grpc" {
			require.Equal(t, baseline[key], values[key])
			continue
		}
		require.Equal(t, "apply_text", op.Identity().PublishedTool)
		b, err := corerunnable.DecodePrepared([]byte(values[key]))
		require.NoError(t, err)
		tool, err := corerunnable.ToolFromPrepared(b)
		require.NoError(t, err)
		require.Equal(t, "apply_text", tool.Name)
		require.Equal(t, "Apply text to one document.", tool.Description)
		require.Equal(t, "EFFECT_MUTATION", tool.Effect.String())
	}
	config(" []")
	require.NoError(t, generate())
	require.NoError(t, bind())
	require.Equal(t, baseline, readPreparedValues(t, target))
}

// The same prepared ID can be both an offered tool and a Runtime dependency.
// Exercise the actual generated profile through owner withdrawal and removal
// of the stale offer, including the slot's concrete resource restriction.
func TestWithdrawingPublishedToolPreservesRuntimeBinding(t *testing.T) {
	ctx := t.Context()
	root, dir := saveConnectRunnableFixture(t, ctx, descriptorSet(t, ingestionFile(slotOperation(false))), "0.1.0")
	t.Chdir(root)
	resetRunnablesFlags(t)
	resetRunnableBindingsFlags(t)
	generate := func(tools string) {
		t.Helper()
		writeFixtureFile(t, filepath.Join(dir, contractSurfacesConfigFile),
			[]byte("schema: "+contractSurfacesConfigSchema+"\ntools: "+tools+"\n"))
		require.NoError(t, RunnablesCmd.RunE(RunnablesCmd, []string{"documents"}))
	}
	generate("\n  - method: " + applyTextMethod + "\n    name: use_source")
	index := readIndex(t, dir)
	require.Len(t, index.Operations, 1)
	key := RunnableBindingKey("documents", index.Operations[0].Name)
	writeSelectionEnvironment(t, root, map[string]environments.ScopeSelections{key: {sourceSelection()}})
	require.NoError(t, RunnableBindingsCmd.RunE(RunnableBindingsCmd, nil))

	profile := filepath.Join(root, "configurations", "selected")
	offers := filepath.Join(profile, "runnable-tools.env")
	writeFixtureFile(t, offers, []byte(fmt.Sprintf("ASSISTANT=[%q]\n", key)))
	writeFixtureFile(t, filepath.Join(profile, "runtime-execution.env"),
		[]byte(fmt.Sprintf("INSTALLATION_JSON={\"contract\":\"runtime.installation/v1\",\"bindings\":[{\"prepared\":%q}]}\n", key)))
	consumer := &resources.Service{Name: "worker", WorkspaceConfigurationDependencies: []string{
		runnables.RunnableBindingsGroup, runnables.RuntimeExecutionGroup,
	}}
	consumer.WithModule("assistant")
	workspace, err := resources.LoadWorkspaceFromDir(ctx, root)
	require.NoError(t, err)
	env, err := runnableBindingsEnvironment(workspace, false)
	require.NoError(t, err)
	resolve := func() (*runnables.Installation, error) {
		t.Helper()
		config, err := configurations.ReadWorkspaceConfigurations(ctx, workspace, env.Runtime())
		require.NoError(t, err)
		return runnables.ResolveInstallation(consumer, []*basev1.Configuration{{Infos: config.Infos}})
	}

	before, err := resolve()
	require.NoError(t, err)
	require.Equal(t, []runnables.AgentTool{{
		Binding: key, Name: "use_source", Audience: "documents.ingestion",
		Scopes: []runnables.KindScope{{ResourceKind: "datasource.sources", Actions: []string{"invoke", "read"}}},
	}}, before.Tools)
	generate("[]")
	require.NoError(t, RunnableBindingsCmd.RunE(RunnableBindingsCmd, nil))
	_, err = resolve()
	require.ErrorIs(t, err, corerunnable.ErrNotATool)
	require.ErrorContains(t, err, "runnable-tools/assistant")
	require.ErrorContains(t, err, key)
	require.ErrorContains(t, err, "remove the offer")

	writeFixtureFile(t, offers, []byte("ASSISTANT=[]\n"))
	after, err := resolve()
	require.NoError(t, err)
	require.True(t, after.OffersDeclared)
	require.Empty(t, after.Tools)
	require.Equal(t, runnables.PreparedSelection{key: true}, after.Keys)
	prepared, err := corerunnable.DecodePrepared([]byte(readPreparedValues(t, filepath.Join(profile, RunnableBindingsGroup+".env"))[key]))
	require.NoError(t, err)
	require.False(t, prepared.GetToolPublished())
	require.Equal(t, []string{"source-a"}, prepared.GetPolicy().GetInvokeScopes()[0].GetResourceIds())
}
