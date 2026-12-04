package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/codefly-dev/cli/pkg/environments"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"google.golang.org/protobuf/proto"
)

// --- What an environment tells a service's agent about its server ---
//
// An environment that replaces a service with one it owns (managed-services)
// or deploys it as its module declares it (in-cluster-services) says so to the
// service's own agent, on Deploy, as one configuration information of the
// service's own configuration (codefly-dev/cli#1346). Before this, the agent
// rendered its in-cluster server for every environment, and the render retained
// only its bootstrap Job — a Job that then ran against a server that was never
// deployed, with a login the managed instance did not have.
//
// The two informations are the agent's vocabulary (codefly-dev/service-postgres,
// managed.go): their keys are named so core's sensitive-key classifier reads
// none of them as a credential — `auth-mode` and `instance-connection-name`,
// the entry's own spellings, are refused by a restricted render — and the
// values are the entry's, verbatim. Nothing here interprets them.
const (
	// ManagedServiceInformation carries the managed-services entry.
	ManagedServiceInformation = "managed-service"
	// InClusterServiceInformation says the environment lists the service in
	// in-cluster-services. It carries no value: the statement is the fact.
	InClusterServiceInformation = "in-cluster-service"

	managedLoginModeKey  = "login-mode"
	managedInstanceKey   = "instance"
	managedOwnerKey      = "owner-principal"
	managedRuntimeKey    = "runtime-principals"
	managedReadOnlyKey   = "read-only-principals"
	managedAuthModeValue = "external-identity"
	// managedScopedLoginMode is the login mode the agent reads as "some of
	// the runtime principals are read-only" (codefly-dev/service-postgres#231):
	// it puts the read-only principals in the store's reader group, a member
	// of exactly its runtime-read-only-roles, and the rest in the writer group.
	// An agent older than that refuses the mode, so a reader is never silently
	// granted write.
	managedScopedLoginMode = "external-identity-scoped"
)

// managedCarriedKeys maps each carried key of a managed-services entry to the
// name the agent reads it under.
var managedCarriedKeys = map[string]string{
	"auth-mode":                managedLoginModeKey,
	"instance-connection-name": managedInstanceKey,
}

// storeServerAgents are the service agents that deploy a database server when
// an environment lets them: the owner's rule (2026-11-12) — "for postgres
// service in codefly, we should have 'managed' vs non-managed, so when render a
// managed, we ONLY render and build the migration so we are SURE we don't
// deploy PG in k8s" — is held here as well as by the agent, so that it does
// not depend on which agent version a module pins (an agent older than
// service-postgres v0.0.149 renders the server for an environment that says
// nothing). The reference is the agent's own (agent.codefly.yaml: publisher,
// kind, name); the version is whatever the module pins.
var storeServerAgents = []resources.Agent{
	{Kind: resources.ServiceAgent, Publisher: "codefly.dev", Name: "postgres"},
}

// deploysAStoreServer reports whether the agent is one of storeServerAgents,
// by its reference — publisher, kind and name — never by what the service or
// the agent happens to be called.
func deploysAStoreServer(agent *resources.Agent) bool {
	if agent == nil {
		return false
	}
	return slices.ContainsFunc(storeServerAgents, func(known resources.Agent) bool {
		return agent.Publisher == known.Publisher && agent.Kind == known.Kind && agent.Name == known.Name
	})
}

// withEnvironmentServiceDeclaration returns the service's configuration with
// the environment's declaration for it appended, or the configuration as it was
// when the environment declares nothing. The result is a copy.
//
// A service whose agent deploys a database server (storeServerAgents) is
// refused by name when the environment declares it in neither block: the CLI
// never lets an environment that forgot to say where the server lives hand the
// agent a Deploy it might answer with a server. The agent refuses the same
// request itself (codefly-dev/service-postgres, managed.go) — that is the
// second line of defence; this one holds for every agent version.
//
// A managed service authenticating as its own identity (auth-mode
// external-identity) is handed two more values the entry cannot carry because
// they are the environment's, not the module's: the owner principal — the
// service-identity declared for the managed service itself, which its bootstrap
// Job logs in as — and the runtime principals — the identities of the services
// of this render that depend on it at run time, which the Job grants access to.
// A managed service with no identity is refused by name: a Job with no identity
// cannot log in, and the refusal belongs here, where the environment is, not in
// the Job's logs.
//
// An external-identity entry may also name read-only-principals: logins that
// reach the store and may only read it. The agent is then asked for the
// external-identity-scoped login mode, handed them as read-only-principals,
// and finds them among the runtime-principals, as it requires of every reader.
// An entry without the key is declared exactly as it was before the key existed.
func withEnvironmentServiceDeclaration(ctx context.Context, configuration *basev1.Configuration, identity *resources.ServiceIdentity, agent *resources.Agent, world *World) (*basev1.Configuration, error) {
	if world == nil || world.Env == nil || identity == nil {
		return configuration, nil
	}
	env := world.Env
	managed, declared := env.ManagedService(identity.Module, identity.Name)
	inCluster := env.InCluster(identity.Module, identity.Name)
	unique := identity.Unique()
	if !declared && !inCluster {
		if deploysAStoreServer(agent) {
			return nil, fmt.Errorf("environment %q declares %s in neither managed-services nor in-cluster-services, and its agent %s deploys a database server: declare the service under in-cluster-services (the server runs in the cluster, as the module declares it) or under managed-services (the environment owns the server, and the render carries the migration alone) on environment %q in workspace.codefly.yaml — a render never deploys a Postgres server by default", env.Name, unique, agent.Identifier(), env.Name)
		}
		return configuration, nil
	}
	if declared && inCluster {
		return nil, fmt.Errorf("environment %q declares %s both managed and in-cluster", env.Name, unique)
	}
	result := &basev1.Configuration{Origin: unique}
	if configuration != nil {
		result = proto.CloneOf(configuration)
	}
	if inCluster {
		result.Infos = append(result.Infos, &basev1.ConfigurationInformation{Name: InClusterServiceInformation})
		return result, nil
	}
	information, err := managedInformation(ctx, world, identity, &managed)
	if err != nil {
		return nil, err
	}
	result.Infos = append(result.Infos, information)
	return result, nil
}

func managedInformation(ctx context.Context, world *World, identity *resources.ServiceIdentity, managed *environments.EnvironmentManagedService) (*basev1.ConfigurationInformation, error) {
	env, unique := world.Env, identity.Unique()
	information := &basev1.ConfigurationInformation{Name: ManagedServiceInformation}
	readers, err := readOnlyPrincipals(env.Name, unique, managed)
	if err != nil {
		return nil, err
	}
	named := map[string]string{}
	if node, ok := managed.Carried[environments.ManagedNamedPrincipalsKey]; ok {
		if err := node.Decode(&named); err != nil || len(named) == 0 {
			return nil, fmt.Errorf("%s: named-principals requires a nonempty mapping of runtime identity names to principals", unique)
		}
	}
	carried := make([]string, 0, len(managedCarriedKeys))
	for key := range managedCarriedKeys {
		carried = append(carried, key)
	}
	sort.Strings(carried)
	values := map[string]string{}
	for _, key := range carried {
		value, present := managed.Carried[key]
		if !present {
			continue
		}
		var text string
		if err := value.Decode(&text); err != nil {
			return nil, fmt.Errorf("environment %q managed service %s: %s is not a string: %w", env.Name, unique, key, err)
		}
		values[managedCarriedKeys[key]] = text
		if managedCarriedKeys[key] == managedLoginModeKey && len(readers) > 0 {
			text = managedScopedLoginMode
		}
		if managedCarriedKeys[key] == managedLoginModeKey && len(named) > 0 {
			text = "external-identity-named"
		}
		information.ConfigurationValues = append(information.ConfigurationValues, &basev1.ConfigurationValue{Key: managedCarriedKeys[key], Value: text})
	}
	if len(readers) > 0 && values[managedLoginModeKey] != managedAuthModeValue {
		return nil, fmt.Errorf("environment %q managed service %s names %s but its auth-mode is %q: read-only principals are logins the cloud issues, so they need auth-mode %s", env.Name, unique, managedReadOnlyKey, values[managedLoginModeKey], managedAuthModeValue)
	}
	if len(named) > 0 && values[managedLoginModeKey] != managedAuthModeValue {
		return nil, fmt.Errorf("%s: named-principals requires external-identity authentication", unique)
	}
	if values[managedLoginModeKey] == managedAuthModeValue {
		owner := env.WorkloadIdentityFor(identity.Module, identity.Name)
		if owner == nil || strings.TrimSpace(owner.Principal) == "" {
			return nil, fmt.Errorf("environment %q manages %s as its own identity (auth-mode %s) but declares no service-identity for it: its bootstrap Job would have no principal to log in as", env.Name, unique, managedAuthModeValue)
		}
		principals, err := runtimePrincipals(ctx, world, identity, managed)
		if err != nil {
			return nil, err
		}
		if slices.Contains(readers, owner.Principal) {
			return nil, fmt.Errorf("environment %q managed service %s names its own service-identity %s among its %s: the migration owner owns the schema and cannot be a read-only login", env.Name, unique, owner.Principal, managedReadOnlyKey)
		}
		// The agent requires every reader to be a runtime principal.
		for _, reader := range readers {
			if !slices.Contains(principals, reader) {
				principals = append(principals, reader)
			}
		}
		if err := appendNamedPrincipals(information, unique, owner.Principal, principals, named); err != nil {
			return nil, err
		}
		sort.Strings(principals)
		information.ConfigurationValues = append(information.ConfigurationValues,
			&basev1.ConfigurationValue{Key: managedOwnerKey, Value: owner.Principal},
			&basev1.ConfigurationValue{Key: managedRuntimeKey, Value: strings.Join(principals, ",")},
		)
		if len(readers) > 0 {
			information.ConfigurationValues = append(information.ConfigurationValues,
				&basev1.ConfigurationValue{Key: managedReadOnlyKey, Value: strings.Join(readers, ",")})
		}
	}
	return information, nil
}

func appendNamedPrincipals(information *basev1.ConfigurationInformation, unique, owner string, principals []string, named map[string]string) error {
	if len(named) > 0 {
		seen := map[string]bool{}
		for name, principal := range named {
			if strings.TrimSpace(name) != name || name == "" || strings.TrimSpace(principal) != principal || principal == "" || strings.Contains(principal, ",") ||
				principal == owner || slices.Contains(principals, principal) || seen[principal] {
				return fmt.Errorf("%s: invalid or overlapping named principal for %q", unique, name)
			}
			seen[principal] = true
		}
		encoded, err := json.Marshal(named)
		if err != nil {
			return err
		}
		information.ConfigurationValues = append(information.ConfigurationValues, &basev1.ConfigurationValue{Key: environments.ManagedNamedPrincipalsKey, Value: string(encoded)})
	}
	return nil
}

// readOnlyPrincipals reads the entry's read-only-principals: absent, nil; present,
// a non-empty list of distinct principals, sorted. A principal is handed to the
// agent comma-joined, so one holding a comma, or blank, is refused by name.
func readOnlyPrincipals(env, unique string, managed *environments.EnvironmentManagedService) ([]string, error) {
	value, present := managed.Carried[environments.ManagedReadOnlyPrincipalsKey]
	if !present {
		return nil, nil
	}
	var readers []string
	if err := value.Decode(&readers); err != nil {
		return nil, fmt.Errorf("environment %q managed service %s: %s is not a list of principals: %w", env, unique, managedReadOnlyKey, err)
	}
	if len(readers) == 0 {
		return nil, fmt.Errorf("environment %q managed service %s: %s is empty: name at least one principal, or leave the key out", env, unique, managedReadOnlyKey)
	}
	for i, reader := range readers {
		reader = strings.TrimSpace(reader)
		if reader == "" || strings.Contains(reader, ",") {
			return nil, fmt.Errorf("environment %q managed service %s: %s names %q, which is not a principal", env, unique, managedReadOnlyKey, readers[i])
		}
		if slices.Contains(readers[:i], reader) {
			return nil, fmt.Errorf("environment %q managed service %s: %s names %s twice", env, unique, managedReadOnlyKey, reader)
		}
		readers[i] = reader
	}
	sort.Strings(readers)
	return readers, nil
}

// runtimePrincipals are the identities the services depending on a managed
// service at run time authenticate as, sorted and distinct. A dependent takes
// its own service-identity, or, absent one, the identity the managed service
// declares for its consumers — the resolution the render's identity projection
// applies to its pods (gitops.soleWorkloadIdentity) — and a dependent with
// neither is refused by name: it would reach the instance as nobody.
func runtimePrincipals(ctx context.Context, world *World, identity *resources.ServiceIdentity, managed *environments.EnvironmentManagedService) ([]string, error) {
	unique := identity.Unique()
	if world.Dependencies == nil {
		return nil, fmt.Errorf("managed service %s: the dependency graph is not loaded, so its runtime principals cannot be named", unique)
	}
	running, err := world.Dependencies.ForStage(resources.StageRun)
	if err != nil {
		return nil, fmt.Errorf("managed service %s: %w", unique, err)
	}
	dependents, err := running.DirectDependents(ctx, unique)
	if err != nil {
		return nil, fmt.Errorf("managed service %s: %w", unique, err)
	}
	var principals []string
	for _, dependent := range dependents {
		module, service, qualified := strings.Cut(dependent.Unique, "/")
		if !qualified {
			return nil, fmt.Errorf("managed service %s: dependent %q is not module-qualified", unique, dependent.Unique)
		}
		consumer := world.Env.WorkloadIdentityFor(module, service)
		if consumer == nil {
			consumer = managed.Identity
		}
		if consumer == nil || strings.TrimSpace(consumer.Principal) == "" {
			return nil, fmt.Errorf("environment %q: %s depends on managed service %s at run time but declares no identity to reach it as (service-identity, or the managed service's identity)", world.Env.Name, dependent.Unique, unique)
		}
		if !slices.Contains(principals, consumer.Principal) {
			principals = append(principals, consumer.Principal)
		}
	}
	sort.Strings(principals)
	return principals, nil
}
