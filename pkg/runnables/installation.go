package runnables

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	corerunnable "github.com/codefly-dev/core/runnable"
	"google.golang.org/protobuf/proto"
)

const RuntimeExecutionGroup = "runtime-execution"
const OfferedToolsGroup = "runnable-tools"

// PreparedSelection compares keys with Runtime configuration lookup semantics.
// An empty selection installs nothing.
type PreparedSelection map[string]bool

func (s PreparedSelection) Includes(key string) bool {
	for selected := range s {
		if resources.Match(selected, key) {
			return true
		}
	}
	return false
}

// PreparedSelectionFor reads the composition's offered tools and Runtime's
// installation references from the actual delivered configuration. Missing
// declarations select nothing. Full installation validation remains Runtime's.
func PreparedSelectionFor(service *resources.Service, delivered []*basev1.Configuration) (PreparedSelection, error) {
	installation, err := ResolveInstallation(service, delivered)
	if err != nil {
		return nil, err
	}
	return installation.Keys, nil
}

// Installation separates the bindings needed for execution from the tools
// the composition offers to this consumer. OffersDeclared records a matching
// operator entry, including []. It does not decide whether the host manages
// this installation. Both missing and empty offers select no tools.
type Installation struct {
	Keys           PreparedSelection
	OffersDeclared bool
	Tools          []AgentTool
}

// AgentTool gives the host the direct audience and permission ceiling for a
// selected tool. Binding is the exact prepared key, even for an aliased offer.
type AgentTool struct {
	Binding  string
	Name     string
	Audience string
	Scopes   []KindScope
}

// KindScope limits the actions requested on a kind. Installation consent
// determines which resources the caller may access.
type KindScope struct {
	ResourceKind string   `json:"resource_kind"`
	Actions      []string `json:"actions"`
}

// KindScopes projects a verified binding's scopes into the same sorted,
// resource-independent permissions for both module grants and agent tools.
// Core has already validated that kinds and actions are unique.
func KindScopes(scopes []*basev1.WorkScopeV1) []KindScope {
	out := make([]KindScope, 0, len(scopes))
	for _, scope := range scopes {
		actions := slices.Clone(scope.GetActions())
		slices.Sort(actions)
		out = append(out, KindScope{ResourceKind: scope.GetResourceKind(), Actions: actions})
	}
	slices.SortFunc(out, func(a, b KindScope) int { return strings.Compare(a.ResourceKind, b.ResourceKind) })
	return out
}

// ResolveInstallation validates each offer against the owner-published
// binding before including it in delivery, reach or authority. A Runtime
// reference alone installs a binding without adding to the agent's tools.
func ResolveInstallation(service *resources.Service, delivered []*basev1.Configuration) (*Installation, error) {
	keys := PreparedSelection{}
	var offered PreparedSelection
	var available []*basev1.ConfigurationValue
	if !slices.Contains(service.WorkspaceConfigurationDependencies, RunnableBindingsGroup) {
		return &Installation{Keys: keys, Tools: []AgentTool{}}, nil
	}
	identity, identityErr := service.Identity()
	module := ""
	if identityErr == nil {
		module = identity.Module
	}
	found := false
	for _, conf := range delivered {
		for _, info := range conf.GetInfos() {
			for _, value := range info.GetConfigurationValues() {
				switch info.GetName() {
				case RunnableBindingsGroup:
					available = append(available, value)
				case OfferedToolsGroup:
					if identityErr != nil {
						return nil, identityErr
					}
					if !resources.Match(value.GetKey(), module) {
						continue
					}
					if offered != nil {
						return nil, fmt.Errorf("runnable-tools/%s has multiple offers for the same consumer", module)
					}
					offered = PreparedSelection{}
					var names []string
					if value.GetSecret() || !strings.HasPrefix(strings.TrimSpace(value.GetValue()), "[") || json.Unmarshal([]byte(value.GetValue()), &names) != nil {
						return nil, fmt.Errorf("runnable-tools/%s must be a public JSON array of prepared ids", module)
					}
					for _, name := range names {
						if offered.Includes(name) {
							return nil, fmt.Errorf("runnable-tools/%s repeats binding %q", module, name)
						}
						offered[name] = true
						keys[name] = true
					}
				case RuntimeExecutionGroup:
					if !slices.Contains(service.WorkspaceConfigurationDependencies, RuntimeExecutionGroup) || !resources.Match(value.GetKey(), "installation-json") {
						continue
					}
					if found || value.GetSecret() {
						return nil, fmt.Errorf("runtime-execution/installation-json must be one public installation declaration")
					}
					found = true
					if err := installationKeys(value.GetValue(), keys); err != nil {
						return nil, fmt.Errorf("runtime-execution/installation-json: %w", err)
					}
				}
			}
		}
	}
	return resolveSelectedBindings(module, keys, offered, available)
}

func resolveSelectedBindings(module string, keys, offered PreparedSelection, available []*basev1.ConfigurationValue) (*Installation, error) {
	result := &Installation{Keys: PreparedSelection{}, OffersDeclared: offered != nil, Tools: make([]AgentTool, 0, len(offered))}
	names := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		source := "runtime-execution/installation-json"
		isTool := offered[key]
		if isTool {
			source = "runnable-tools/" + module
		}
		var match *basev1.ConfigurationValue
		for _, v := range available {
			if !resources.Match(v.GetKey(), key) {
				continue
			}
			if match != nil {
				return nil, fmt.Errorf("%s names ambiguous operation %q", source, key)
			}
			match = v
		}
		if match == nil {
			return nil, fmt.Errorf("%s names unknown or unprepared operation %q", source, key)
		}
		result.Keys[match.GetKey()] = true
		if !isTool {
			continue
		}
		binding, err := DecodeUnresolvedPrepared(match.GetValue())
		if err != nil {
			return nil, fmt.Errorf("%s binding %q: %w", source, key, err)
		}
		tool, err := corerunnable.ToolFromPrepared(binding)
		if errors.Is(err, corerunnable.ErrNotATool) {
			return nil, fmt.Errorf("%s binding %q: %w. To keep it workflow-only, remove the offer from runnable-tools. To publish it, the owner must select the operation in contracts.codefly.yaml and regenerate runnables, then the composition must regenerate runnable-bindings", source, match.GetKey(), err)
		}
		if err != nil {
			return nil, fmt.Errorf("%s binding %q: %w", source, key, err)
		}
		if other, ok := names[tool.Name]; ok {
			return nil, fmt.Errorf("%s duplicate tool name %q on %s and %s", source, tool.Name, other, key)
		}
		names[tool.Name] = key
		// Lookup scopes are a validated subset of invoke scopes.
		result.Tools = append(result.Tools, AgentTool{
			Binding: match.GetKey(), Name: tool.Name, Audience: binding.Policy.Audience,
			Scopes: KindScopes(binding.Policy.InvokeScopes),
		})
	}
	slices.SortFunc(result.Tools, func(a, b AgentTool) int { return strings.Compare(a.Binding, b.Binding) })
	return result, nil
}

func installationKeys(raw string, keys PreparedSelection) error {
	type installation struct {
		Contract string `json:"contract"`
		Bindings []struct {
			Prepared string `json:"prepared"`
		} `json:"bindings"`
	}
	var documents []installation
	if strings.HasPrefix(strings.TrimSpace(raw), "[") {
		if err := json.Unmarshal([]byte(raw), &documents); err != nil {
			return fmt.Errorf("invalid installation list")
		}
	} else {
		var document installation
		if err := json.Unmarshal([]byte(raw), &document); err != nil {
			return fmt.Errorf("invalid installation object")
		}
		documents = append(documents, document)
	}
	for i, document := range documents {
		if document.Contract != "runtime.installation/v1" {
			return fmt.Errorf("installation %d must declare runtime.installation/v1", i)
		}
		for _, binding := range document.Bindings {
			if binding.Prepared != "" {
				keys[binding.Prepared] = true
			}
		}
	}
	return nil
}

// SelectPreparedConfigurations copies only the filtered group, so resolving
// one service never narrows the manager's catalog for another service.
func SelectPreparedConfigurations(delivered []*basev1.Configuration, keys PreparedSelection) []*basev1.Configuration {
	if keys == nil {
		return delivered
	}
	return filterPrepared(delivered, func(v *basev1.ConfigurationValue) bool { return keys.Includes(v.GetKey()) })
}

func filterPrepared(delivered []*basev1.Configuration, keep func(*basev1.ConfigurationValue) bool) []*basev1.Configuration {
	out := slices.Clone(delivered)
	for i, conf := range out {
		for _, info := range conf.GetInfos() {
			if info.GetName() != RunnableBindingsGroup {
				continue
			}
			out[i] = proto.CloneOf(conf)
			for _, cloned := range out[i].Infos {
				if cloned.GetName() == RunnableBindingsGroup {
					cloned.ConfigurationValues = slices.DeleteFunc(cloned.ConfigurationValues, func(v *basev1.ConfigurationValue) bool { return !keep(v) })
				}
			}
			break
		}
	}
	return out
}

// PreparedConfigurationsFor applies the installation selection at delivery.
func PreparedConfigurationsFor(service *resources.Service, delivered []*basev1.Configuration) ([]*basev1.Configuration, error) {
	keys, err := PreparedSelectionFor(service, delivered)
	if err != nil {
		return nil, fmt.Errorf("service %s: %w", service.Name, err)
	}
	identity, identityErr := service.Identity()
	if identityErr != nil || !slices.Contains(service.WorkspaceConfigurationDependencies, RunnableBindingsGroup) {
		return SelectPreparedConfigurations(delivered, keys), nil
	}
	// Workflow owners verify the contract they serve. Include their own
	// public descriptors at delivery only, never in the caller selection.
	return filterPrepared(delivered, func(v *basev1.ConfigurationValue) bool {
		if keys.Includes(v.GetKey()) {
			return true
		}
		if v.GetSecret() || !strings.HasPrefix(v.GetKey(), BindingKey(identity.Module, "")) {
			return false
		}
		b, err := DecodeUnresolvedPrepared(v.GetValue())
		if err != nil || b.GetToolPublished() {
			return false
		}
		op := b.GetOperation()
		return op.GetModule() == identity.Module && op.GetService() == service.Name
	}), nil
}
