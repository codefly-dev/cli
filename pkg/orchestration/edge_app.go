package orchestration

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	compositionv1 "github.com/codefly-dev/authority/libraries/authority-client/go/gen/host/composition/v1"
	solutionhost "github.com/codefly-dev/authority/libraries/solutionhost/go"
	"github.com/codefly-dev/cli/pkg/methodpolicy"
	"github.com/codefly-dev/cli/pkg/solutionrun"
	"github.com/codefly-dev/core/configurations"
	modulecontract "github.com/codefly-dev/core/contracts/module"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/solution/manifest"
)

const (
	solutionAppKey       = "SOLUTION_APP"
	solutionAppGrantsKey = "SOLUTION_APP_GRANTS"
)

// Both inputs stay in the authored edge group. Only the selection is used
// to build routes. Edge owns the JSON grammar and grant decisions.
func edgeAppInputs(infos []*basev1.ConfigurationInformation) (map[string]string, error) {
	inputs := make(map[string]string)
	for _, info := range infos {
		if !resources.Match(info.GetName(), edgeGroup) {
			continue
		}
		for _, value := range info.GetConfigurationValues() {
			key := resources.NameToKey(value.GetKey())
			if key != solutionAppKey && key != solutionAppGrantsKey {
				continue
			}
			if info.GetName() != edgeGroup {
				return nil, fmt.Errorf("edge/%s must be supplied in the edge group", key)
			}
			if inputs[key] != "" || value.GetSecret() || strings.TrimSpace(value.GetValue()) == "" ||
				value.GetModuleArtifact() != nil || value.GetResolvedModuleArtifact() != nil ||
				len(resources.ConfigurationValueEndpointReferences(value)) != 0 {
				return nil, fmt.Errorf("edge/%s requires exactly one public, nonblank literal value", key)
			}
			inputs[key] = value.GetValue()
		}
	}
	if len(inputs) == 1 {
		return nil, fmt.Errorf("edge/SOLUTION_APP and edge/SOLUTION_APP_GRANTS must be supplied together")
	}
	return inputs, nil
}

// A root overlay or invocation override of one key says nothing about the
// other. Match each effective value to its own source, including when a
// module ships the very same value as the operator.
func (r *WorkspaceConfigurationReader) checkEdgeAppSource(ctx context.Context, env *resources.Environment, configs []*basev1.Configuration) error {
	inputs, err := edgeAppInputs(workspaceConfigurationInfos(configs))
	if err != nil || len(inputs) == 0 {
		return err
	}
	if !r.localRun || env.Name != LocalEnvironmentName {
		return fmt.Errorf("edge/SOLUTION_APP and edge/SOLUTION_APP_GRANTS require a native local run")
	}
	overrides, err := resources.DecodeWorkspaceConfigurationOverrides(os.Getenv(resources.WorkspaceConfigurationOverridesEnvironment))
	if err != nil {
		return err
	}
	for _, override := range overrides {
		key := resources.NameToKey(override.Key)
		if resources.Match(override.Name, edgeGroup) && !override.Secret && inputs[key] == override.Value {
			delete(inputs, key)
		}
	}
	if len(inputs) == 0 {
		return nil
	}
	provided, err := configurations.ReadWorkspaceConfigurations(ctx, r.workspace, env, ModuleArtifactResolverFor(r.workspace))
	if err != nil {
		return err
	}
	for _, key := range []string{solutionAppKey, solutionAppGrantsKey} {
		if value, needed := inputs[key]; needed && !rootEdgeAppValue(provided, key, value) {
			return fmt.Errorf("edge/%s must be selected by the operator in the workspace root or a workspace configuration override", key)
		}
	}
	return nil
}

// Core can report multiple contributors for a key extended from an import.
// Require one root source and bind that evidence to the value we loaded.
func rootEdgeAppValue(provided *configurations.WorkspaceConfigurations, key, value string) bool {
	found := false
	for _, origin := range provided.Origins {
		if origin.GetGroup() != edgeGroup || !resources.Match(origin.GetKey(), key) {
			continue
		}
		if found || !strings.HasPrefix(origin.GetFile(), "configurations/") {
			return false
		}
		found = true
	}
	records, err := solutionhost.ConfigurationValues(provided.Infos).Records(edgeGroup)
	return found && err == nil && slices.ContainsFunc(records, func(record modulecontract.Record) bool {
		return resources.Match(record.Key, key) && !record.Secret && record.Value == value
	})
}

// App calls carry a person's Work Context. The only valid destination
// is the HTTP listener of the one service consuming the hop route table.
func appHopReference(services []*resources.Service) (string, error) {
	var hop *resources.Service
	for _, service := range services {
		if slices.Contains(service.WorkspaceConfigurationDependencies, hopRoutesGroup) {
			if hop != nil {
				return "", fmt.Errorf("multiple services declare %s", hopRoutesGroup)
			}
			hop = service
		}
	}
	if hop == nil {
		return "", fmt.Errorf("no service declares %s", hopRoutesGroup)
	}
	for _, endpoint := range hop.Endpoints {
		if endpoint.Name == "http" && endpoint.API == httpAPI {
			return "${endpoint:" + hop.MustUnique() + "/" + endpoint.Name + "}", nil
		}
	}
	return "", fmt.Errorf("%s must declare its http listener", hop.MustUnique())
}

// Only the Connect procedures that actually enter the edge table participate.
// A second listener for the same procedure cannot decide its policy by order.
type appMethod struct {
	audience  string
	policy    *compositionv1.MethodPolicyV1
	streaming bool
}
type appMethods map[string][]appMethod

func (methods appMethods) observe(audience string) methodpolicy.ProcedureObserver {
	return func(policy *compositionv1.MethodPolicyV1, streaming bool) {
		key := policy.GetMethod()
		methods[key] = append(methods[key], appMethod{audience, policy, streaming})
	}
}

// Requires returns the full binding ceiling for Core, including conditional
// permissions. The app request is checked separately against requires alone.
func (methods appMethods) Requires(audience, procedure string) ([]string, error) {
	matches := methods[procedure]
	if len(matches) != 1 {
		return nil, fmt.Errorf("expected one published Connect procedure, found %d", len(matches))
	}
	method := matches[0]
	if method.audience != audience {
		return nil, fmt.Errorf("selected Connect procedure belongs to %q, not %q", method.audience, audience)
	}
	if method.streaming {
		return nil, fmt.Errorf("app calls must be unary")
	}
	if method.policy.GetAnyCheckedCaller() || len(method.policy.GetRequires()) == 0 {
		return nil, fmt.Errorf("app calls require explicit method scopes")
	}
	var scopes []string
	for _, scope := range slices.Concat(method.policy.GetRequires(), method.policy.GetCarries()) {
		for _, action := range scope.GetActions() {
			scopes = append(scopes, scope.GetResourceKind()+":"+action)
		}
	}
	return scopes, nil
}

func checkAppScopes(policy *compositionv1.MethodPolicyV1, scopes []string) error {
	required := make(map[string]string)
	for _, scope := range policy.GetRequires() {
		kind := scope.GetResourceKind()
		if _, seen := required[kind]; seen || len(scope.GetActions()) != 1 {
			return fmt.Errorf("app calls require one action per kind")
		}
		required[kind] = scope.GetActions()[0]
	}
	for _, scope := range scopes {
		kind, action, _ := strings.Cut(scope, ":")
		if required[kind] != action {
			return fmt.Errorf("scope %q is not required by the published policy for %s", scope, policy.GetMethod())
		}
		delete(required, kind)
	}
	if len(required) != 0 {
		return fmt.Errorf("scopes must match the published policy for %s", policy.GetMethod())
	}
	return nil
}

func loadEdgeApp(ctx context.Context, workspace *resources.Workspace, selected string, mounts []string, infos []*basev1.ConfigurationInformation, methods appMethods, hop string) (*manifest.AppRuntime, error) {
	solution, name, ok := strings.Cut(selected, "/")
	if !ok || solution == "" || name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("expected <solution>/<app>")
	}
	if !slices.Contains(mounts, solution) {
		return nil, fmt.Errorf("solution %q is not mounted in edge/MODULES", solution)
	}
	module, err := workspace.LoadModuleFromName(ctx, solution)
	if err != nil {
		return nil, err
	}
	declared, err := solutionrun.ModuleSolution(module)
	if err != nil {
		return nil, err
	}
	if declared == nil || declared.SchemaVersion != manifest.SchemaVersionV1 {
		return nil, fmt.Errorf("%q is not a solution with a v1 %s", solution, manifest.FileName)
	}
	app, err := manifest.LoadAppRuntime(module.Dir(), solution, name)
	if err != nil {
		return nil, err
	}
	contract, err := modulecontract.Load(module.Dir())
	if err != nil {
		return nil, err
	}
	if contract.Principal != solution {
		return nil, fmt.Errorf("contract principal %q differs from solution %q", contract.Principal, solution)
	}
	if !contract.OwnerAware {
		return nil, fmt.Errorf("standalone apps require an owner-aware solution contract")
	}
	// The edge can mount a module for REST alone even when it publishes
	// Connect behind the hop. Only a configured Connect face is routable.
	values := solutionhost.ConfigurationValues(infos)
	edge, err := values.Records(edgeGroup)
	if err != nil {
		return nil, err
	}
	for _, action := range app.Actions {
		if action.Call == nil {
			continue
		}
		if err := methods.checkCall(contract, values, action.Call); err != nil {
			return nil, fmt.Errorf("operation %s: %w", action.Operation, err)
		}
		key := resources.NameToKey(action.Call.Audience) + "_CONNECT"
		found := false
		for _, record := range edge {
			if resources.Match(record.Key, key) {
				if found || record.Secret || record.Value != hop {
					return nil, fmt.Errorf("edge/%s must be exactly one reference to %s", key, hop)
				}
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("operation %s requires edge/%s", action.Operation, key)
		}
	}
	return app, nil
}

func (methods appMethods) checkCall(contract *modulecontract.Contract, values modulecontract.Values, call *manifest.AppCall) error {
	const invoke = modulecontract.OperationInvoke
	i := slices.IndexFunc(contract.Bindings, func(b modulecontract.Binding) bool { return b.ID == call.Binding })
	if i < 0 || !slices.Contains(contract.Bindings[i].Calls[invoke], call.Procedure) {
		return fmt.Errorf("binding %q must declare %s in calls.invoke", call.Binding, call.Procedure)
	}
	binding := contract.Bindings[i]
	// Resolve just this declared call. A binding may also invoke writes or
	// non-Connect methods whose combined ceiling must never reach this app.
	projection := modulecontract.Contract{
		Schema: contract.Schema, Principal: contract.Principal, Namespaces: contract.Namespaces,
		Queues: contract.Queues, ScopeCeilings: contract.ScopeCeilings, Destinations: contract.Destinations,
		Bindings: []modulecontract.Binding{{
			ID: binding.ID, Audience: binding.Audience, BindingKey: binding.BindingKey,
			Operations: []string{invoke}, Calls: map[string][]string{invoke: {call.Procedure}},
		}},
	}
	resolved, err := projection.Resolve(values, modulecontract.WithCallees(methods))
	if err != nil {
		return err
	}
	target := resolved.Bindings[0]
	if target.Audience != call.Audience {
		return fmt.Errorf("binding %q does not address %q", call.Binding, call.Audience)
	}
	if target.BindingKey != "" && target.BindingKey != call.Binding {
		return fmt.Errorf("binding %q resolves to a different binding key", call.Binding)
	}
	// Resolve succeeded only after Requires found one matching procedure.
	return checkAppScopes(methods[call.Procedure][0].policy, call.Scopes)
}
