package generate

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/cli"
	runnablespkg "github.com/codefly-dev/cli/pkg/runnables"
	"github.com/codefly-dev/core/composition"
	modulecontract "github.com/codefly-dev/core/contracts/module"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runnablev1 "github.com/codefly-dev/core/generated/go/codefly/runnable/v1"
	"github.com/codefly-dev/core/resources"
	corerunnable "github.com/codefly-dev/core/runnable"
	"github.com/codefly-dev/core/shared"
	"github.com/spf13/cobra"
	googleproto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

var (
	runnablesOutput string
	runnablesCheck  bool
)

// RunnablesCmd derives a Runnable package for every method a module's
// published contracts mark as an operation.
var RunnablesCmd = &cobra.Command{
	Use:   "runnables [module]",
	Short: "Derive SERVICE-facility Runnable packages and publish owner-selected tools",
	Long: `Derive a Runnable package for every gRPC method a module's published contracts
serve behind the authority hop, and every REST route a solution's published
OpenAPI document marks. Publish agent tools explicitly in the owner's
contracts.codefly.yaml under tools. Each entry names a method (or VERB /path),
optionally service, endpoint, name and description. Omission publishes none.

A method that declares its authority policy (authority.hop.v1.policy) is an
operation by default. When all required and optional actions are "read",
it can be recomputed without a receipt. Any other action
derives a mutation resolved by its effect receipt through the SDK's generic
lookup. The codefly.runnable.v1.operation option overrides those defaults, and
codefly.runnable.v1.exclude prevents derivation altogether. The message
descriptors say what the contract is, by their proto3 JSON. Nothing is written
twice.

A solution publishes its routes as one OpenAPI document (Swagger 2.0 or
OpenAPI 3), and every route marked x-codefly-operation derives the same way:
solution-runtime-go marks each read the backend serves, so a GET read becomes a
read-only operation whose query parameters are its input. Its directory is named by
the route's operationId. No flag names a route. A document that marks no route
although its routes declare read-only policies — rendered by the runtime's
InterfaceDocument rather than Server.InterfaceArtifact, or by a runtime from
before the marker — names each such read as not an operation.

The input is what ` + "`codefly generate contracts`" + ` already wrote — each endpoint's
served procedures in the API catalog and its serialized FileDescriptorSet, or
its OpenAPI document.
Run that first. Only served methods are derived; a declared Lookup must be
served on the same endpoint. No flag names a method.

For each marked method this writes, under contracts/runnables:

  <service>/<endpoint>/<Method>/runnable-package.json   the canonical package
  <service>/<endpoint>/<Method>/operation.json          its execution policy and authority
  index.json                                            one row per operation

and the same, under <service>/<endpoint>/<operationId>/, for each marked route.

The tree is fully owned: a method that is no longer an operation loses its
directory. A module with no operation writes an empty index, not an error.

A method derived by default that cannot be one — a stream, a policy requiring
nothing, a payload proto3 JSON cannot carry — is listed and left a plain call.
A method carrying the option that core refuses is named and skipped, and the
command exits non-zero after reporting every one of them.

--check is the CI drift gate: it regenerates into a temporary directory and
prints a unified diff of what differs, without writing anything.

Examples:
  codefly generate runnables
  codefly generate runnables documents
  codefly generate runnables releases          # a solution: its marked routes
  codefly generate runnables --check`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(_ *cobra.Command, args []string) error {
		ctx, done := common.NewContext()
		defer done()
		ctx, stop := common.SignalContext(ctx)
		defer stop()

		// Pins first, for the reason `generate contracts` gives: this verb
		// loads the same modules and services.
		workspace, err := common.LoadWorkspaceWithPinnedModules(ctx)
		if err != nil {
			return err
		}

		var module *resources.Module
		if len(args) == 1 {
			module, err = workspace.LoadModuleFromName(ctx, args[0])
		} else {
			module, err = common.LoadModule(ctx)
		}
		if err != nil {
			return err
		}

		output := runnablesOutput
		if output == "" {
			output = filepath.Join(module.Dir(), filepath.FromSlash(runnablespkg.DerivedDir))
		} else if output, err = shared.SolvePath(output); err != nil {
			return fmt.Errorf("cannot solve output path: %w", err)
		}

		derived, err := deriveRunnables(ctx, workspace, module)
		if err != nil {
			return fmt.Errorf("cannot derive the runnables of module %s: %w", module.Name, err)
		}

		if runnablesCheck {
			return runRunnablesCheck(derived, output)
		}
		// A refused method fails the command, and a command that fails must
		// leave the tree exactly as it found it. Writing the methods that did
		// derive would delete the refused one's committed package — asserting
		// the module no longer publishes an operation whose payload the owner
		// merely broke — and the deletion survives the non-zero exit, ready to
		// be committed by anyone who does not read it.
		if refusal := derived.refusal(); refusal != nil {
			return refusal
		}
		if err = writeDerivedTree(ctx, derived.files, output); err != nil {
			return fmt.Errorf("cannot write the derived runnables to %s: %w", output, err)
		}
		derived.report()
		cli.Header(1, "Derived %d runnable operation(s), published %d tool(s)", len(derived.index.Operations), len(derived.published))
		return nil
	},
}

func init() {
	RunnablesCmd.Flags().StringVar(&runnablesOutput, "output", "", "output directory for derived runnables (default: <module dir>/contracts/runnables)")
	RunnablesCmd.Flags().BoolVar(&runnablesCheck, "check", false, "do not write; exit 1 with a unified diff if the on-disk tree differs from what would be generated")
}

// derivation is everything one walk produced: the files the tree should hold,
// the index that names them, and the methods that were refused.
type derivation struct {
	index          *runnablespkg.Index
	files          map[string][]byte
	publication    *modulecontract.Contract
	publicationErr error
	// publicationAbsent means the module publishes no contract AT ALL, as
	// distinct from publishing one that could not be read.
	publicationAbsent bool
	// release is the module's own release version, empty for a module that
	// declares no package manifest.
	release string
	// workspaceDir is the root the derived directories are located relative
	// to. It is not part of the identity — a checkout-dependent path would
	// give one release a different digest per machine.
	workspaceDir string
	refusals     []string
	// notices are methods a default derivation left plain calls, and why.
	notices []string
	// origins says, per operation name, whether the owner declared it and
	// what its tool's effect is.
	origins   map[string]derivedOperation
	tools     []toolSelection
	matches   []toolMatch
	published map[string]string
}

// A notice on one listener only prevents publication if no listener matched.
// A hard refusal is already reported, even if another listener matched.
type toolMatch struct {
	source  string
	notices []string
	refused bool
}

// refusal reports every method that could not be derived. They are collected
// rather than returned at the first one: an owner fixing a contract wants the
// whole list, not one method per run.
func (d *derivation) refusal() error {
	if len(d.refusals) == 0 {
		return nil
	}
	return fmt.Errorf("%d method(s) cannot be derived as runnable operations:\n  %s",
		len(d.refusals), strings.Join(d.refusals, "\n  "))
}

// derivedOperation is what the report says of one operation: where it came
// from and what it does.
type derivedOperation struct {
	explicit bool
	// marker is a route its document marks (x-codefly-operation).
	marker bool
	effect string
}

// report says what the run made of the module, so an owner learns which of
// its methods became tools without reading the tree: each operation with its
// origin, effect and selected tool name, and the methods left as plain calls.
//
// One method published on several endpoints (gRPC and Connect) is several
// operations but one method, so the summary counts and names methods, each
// once, and a notice is printed once per method.
func (d *derivation) report() {
	var defaults, mutations []string
	for i := range d.index.Operations {
		entry := &d.index.Operations[i]
		operation := d.origins[entry.Name]
		origin := "option"
		switch {
		case operation.marker:
			origin = "marker"
		case !operation.explicit:
			origin = "default"
			defaults = appendOnce(defaults, entry.Method)
			if operation.effect == runnablev1.ToolExposure_EFFECT_MUTATION.String() {
				mutations = appendOnce(mutations, entry.Method)
			}
		}
		exposure := "workflow only"
		if entry.PublishedTool != "" {
			exposure = "tool " + entry.PublishedTool
		}
		cli.Info("runnables: %s  %s  %s  %s  %s  %s", entry.Name, entry.Method, origin, strings.TrimPrefix(operation.effect, "EFFECT_"), exposure, entry.Digest)
	}
	var notices []string
	for _, notice := range d.notices {
		notices = appendOnce(notices, notice)
	}
	for _, notice := range notices {
		cli.Info("runnables: not an operation: %s", notice)
	}
	if len(defaults) == 0 {
		return
	}
	cli.Info("runnables: %d method(s) derived by default from their authority policy, %d of them mutations: %s",
		len(defaults), len(mutations), strings.Join(mutations, ", "))
}

// deriveRunnables walks every protobuf contract the module published and
// derives the operations its methods declare.
func deriveRunnables(ctx context.Context, workspace *resources.Workspace, module *resources.Module) (*derivation, error) {
	return deriveRunnablesIn(ctx, workspace.Name, workspace.Dir(), module)
}

// deriveRunnablesIn is deriveRunnables for a caller that holds the workspace's
// name and root rather than a loaded workspace — a release, which reads the
// repository's committed declarations only.
func deriveRunnablesIn(ctx context.Context, workspaceName, workspaceDir string, module *resources.Module) (*derivation, error) {
	catalog, err := loadPublishedContracts(module)
	if err != nil {
		return nil, err
	}

	release, err := moduleReleaseVersion(module)
	if err != nil {
		return nil, err
	}

	config, err := loadContractConfig(module)
	if err != nil {
		return nil, err
	}
	derived := &derivation{
		tools:        config.Tools,
		matches:      make([]toolMatch, len(config.Tools)),
		published:    map[string]string{},
		release:      release,
		workspaceDir: workspaceDir,
		index: &runnablespkg.Index{
			Schema:     runnablespkg.IndexSchema,
			Workspace:  workspaceName,
			Module:     module.Name,
			Operations: []runnablespkg.IndexEntry{},
		},
		files:   map[string][]byte{},
		origins: map[string]derivedOperation{},
	}
	// Load the selected owner's declaration once. A module with no operations
	// still produces an empty index; an operation cannot publish without it.
	derived.publication, derived.publicationErr = modulecontract.Load(module.Dir())
	// Whether the module HAS a declaration is a different question from
	// whether it could be read, and only an existence observation answers it.
	// Core's loader reads through os.Root, which reports a dangling in-root
	// symlink as fs.ErrNotExist — so the error alone cannot tell "this module
	// publishes no contract" from "its contract is a broken link". Core keeps
	// owning the content; this is only the entry.
	derived.publicationAbsent = derived.publicationErr != nil && !publicationEntryExists(module.Dir())

	var endpoints []composition.APIContractEndpoint
	if catalog != nil {
		endpoints = append(endpoints, catalog.Endpoints...)
	}
	sort.Slice(endpoints, func(i, j int) bool {
		if endpoints[i].Service != endpoints[j].Service {
			return endpoints[i].Service < endpoints[j].Service
		}
		return endpoints[i].Endpoint < endpoints[j].Endpoint
	})

	agents := map[string]*basev1.Agent{}
	for i := range endpoints {
		endpoint := &endpoints[i]
		derive := deriveEndpoint
		switch endpoint.Kind {
		case composition.APIContractKindProtobuf:
		case composition.APIContractKindOpenAPI:
			derive = deriveOpenAPIEndpoint
		default:
			continue
		}
		agent, ok := agents[endpoint.Service]
		if !ok {
			if agent, err = ownerAgent(ctx, module, endpoint.Service); err != nil {
				return nil, err
			}
			agents[endpoint.Service] = agent
		}
		if err = derive(module, endpoint, agent, derived); err != nil {
			return nil, err
		}
	}

	for i, selection := range derived.tools {
		match := derived.matches[i]
		if match.source != "" || match.refused {
			continue
		}
		if len(match.notices) > 0 {
			derived.refusals = append(derived.refusals, match.notices...)
			continue
		}
		derived.refusals = append(derived.refusals, fmt.Sprintf("%s tools[%d]: %q does not match a derived operation on the selected service and endpoint", contractSurfacesConfigFile, i, selection.Method))
	}
	indexBytes, err := marshalIndented(derived.index)
	if err != nil {
		return nil, err
	}
	derived.files[runnablespkg.IndexFileName] = indexBytes
	return derived, nil
}

// ownerAgent returns the service agent a derived package records. A method an
// owner already publishes is built by the owner's own builder, so the package
// names that agent rather than a runnable one.
func ownerAgent(ctx context.Context, module *resources.Module, serviceName string) (*basev1.Agent, error) {
	service, err := module.LoadServiceFromName(ctx, serviceName)
	if err != nil {
		return nil, fmt.Errorf("cannot load service %s: %w", serviceName, err)
	}
	if service.Agent == nil {
		return nil, fmt.Errorf("service %s/%s pins no agent; a derived package records the owner's own builder", module.Name, serviceName)
	}
	// core refuses a package whose agent is "latest", and core's own agent
	// parsing defaults a version-less agent to it, so an unpinned service
	// would fail deep inside package validation with no mention of the
	// service that has to be edited.
	if service.Agent.Version == "" || service.Agent.Version == "latest" {
		return nil, fmt.Errorf("service %s/%s pins agent %s at no version; a derived package is an immutable release and cannot record \"latest\"",
			module.Name, serviceName, service.Agent.Name)
	}
	agent, err := service.Agent.Proto()
	if err != nil {
		return nil, fmt.Errorf("service %s/%s agent: %w", module.Name, serviceName, err)
	}
	return agent, nil
}

// deriveEndpoint derives every marked method one endpoint publishes.
func deriveEndpoint(module *resources.Module, endpoint *composition.APIContractEndpoint, agent *basev1.Agent, derived *derivation) error {
	contract := filepath.Join(module.Dir(), filepath.FromSlash(endpoint.Path))
	data, err := os.ReadFile(contract) //nolint:gosec // the path comes from the module's own contract catalog
	if err != nil {
		return fmt.Errorf("cannot read the contract of %s/%s: %w", endpoint.Service, endpoint.Endpoint, err)
	}
	var set descriptorpb.FileDescriptorSet
	if err = googleproto.Unmarshal(data, &set); err != nil {
		return fmt.Errorf("cannot parse %s: %w", contract, err)
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		return fmt.Errorf("cannot resolve the descriptors of %s/%s: %w", endpoint.Service, endpoint.Endpoint, err)
	}

	owner := corerunnable.ServiceOwner{
		Module:   module.Name,
		Audience: derived.audience(),
		Service:  endpoint.Service,
		Endpoint: endpoint.Endpoint,
		Agent:    agent,
	}
	methods, err := endpointProcedures(&set, endpoint)
	if err != nil {
		return err
	}
	for _, method := range methods {
		if err = deriveMethod(module, endpoint, owner, files, method, methods, derived); err != nil {
			return err
		}
	}
	return nil
}

// deriveMethod derives one method. A method that carries no option is not an
// operation, which is an answer rather than a failure; anything else the
// derivation refuses is recorded and the walk continues.
func deriveMethod(module *resources.Module, endpoint *composition.APIContractEndpoint, owner corerunnable.ServiceOwner, files *protoregistry.Files, fullMethod string, served []string, derived *derivation) error {
	name := methodName(fullMethod)
	location, err := derived.location(module, endpoint, name, name)
	if err != nil {
		return err
	}
	pkg, spec, err := corerunnable.PackageFromMethod(files, location, owner, fullMethod)
	if err == nil && spec.LookupMethod != "" && !slices.Contains(served, spec.LookupMethod) {
		err = fmt.Errorf("endpoint %s/%s does not serve lookup method %s", endpoint.Service, endpoint.Endpoint, spec.LookupMethod)
	}
	if !derived.admitted(endpoint, fullMethod, err) {
		return nil
	}
	return derived.record(endpoint, name, pkg, spec, derivedOperation{explicit: spec.Declared, effect: spec.Tool.GetEffect().String()})
}

// deriveOpenAPIEndpoint derives every route one OpenAPI contract marks with
// x-codefly-operation — a solution's backend publishes one, marking each read
// it serves — through the same writers a method goes through, so a route and a
// method land in one tree, one index and one binding key space. Routes are
// walked in path then method order, so the index is a function of the document.
func deriveOpenAPIEndpoint(module *resources.Module, endpoint *composition.APIContractEndpoint, agent *basev1.Agent, derived *derivation) error {
	contract := filepath.Join(module.Dir(), filepath.FromSlash(endpoint.Path))
	document, err := os.ReadFile(contract) //nolint:gosec // the path comes from the module's own contract catalog
	if err != nil {
		return fmt.Errorf("cannot read the contract of %s/%s: %w", endpoint.Service, endpoint.Endpoint, err)
	}
	parsed, err := corerunnable.ParseOpenAPIDocument(document)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", contract, err)
	}
	owner := corerunnable.ServiceOwner{Module: module.Name, Audience: derived.audience(), Service: endpoint.Service, Endpoint: endpoint.Endpoint, Agent: agent}
	paths := make([]string, 0, len(parsed.Paths))
	for path := range parsed.Paths {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	marked := 0
	for _, path := range paths {
		item := parsed.Paths[path]
		if item == nil {
			continue
		}
		for _, route := range []struct {
			method    string
			operation *corerunnable.OpenAPIOperation
		}{{"GET", item.Get}, {"POST", item.Post}, {"PUT", item.Put}} {
			if route.operation == nil || len(route.operation.Marker) == 0 {
				continue
			}
			marked++
			if err = deriveRoute(module, endpoint, owner, document, route.method, path, route.operation.OperationID, derived); err != nil {
				return err
			}
		}
	}
	if marked == 0 {
		derived.notices = append(derived.notices, unmarkedReads(document, endpoint)...)
	}
	return nil
}

// unmarkedReads names the reads of a document that marks no route at all
// although its routes declare policies requiring only read: the signature of
// an artifact rendered by solution-runtime-go's InterfaceDocument rather than
// Server.InterfaceArtifact, or by a runtime from before the marker existed.
// Either way every read is silently skipped, so each is named. A document that
// marks some routes and not others is the owner's choice (Operation.Exclude)
// and says nothing.
func unmarkedReads(document []byte, endpoint *composition.APIContractEndpoint) []string {
	type requirement struct {
		Actions []string `json:"actions"`
	}
	var parsed struct {
		Paths map[string]map[string]struct {
			Policy *struct {
				Requires []requirement `json:"requires"`
				Carries  []requirement `json:"carries"`
			} `json:"x-codefly-authority-policy"`
		} `json:"paths"`
	}
	if json.Unmarshal(document, &parsed) != nil {
		return nil
	}
	var notices []string
	for path, methods := range parsed.Paths {
		for method, operation := range methods {
			if operation.Policy == nil || len(operation.Policy.Requires) == 0 ||
				slices.ContainsFunc(slices.Concat(operation.Policy.Requires, operation.Policy.Carries), func(r requirement) bool {
					return len(r.Actions) != 1 || r.Actions[0] != corerunnable.ReadOnlyScopeAction
				}) {
				continue
			}
			notices = append(notices, fmt.Sprintf("%s: %s/%s requires only %q but its document marks no route x-codefly-operation; render the artifact with solution-runtime-go's Server.InterfaceArtifact (InterfaceDocument, and a runtime before the marker, mark none)",
				corerunnable.Route(method, path), endpoint.Service, endpoint.Endpoint, corerunnable.ReadOnlyScopeAction))
		}
	}
	sort.Strings(notices)
	return notices
}

// deriveRoute derives one marked route. Its directory is named by the route's
// operationId — the identity the document publishes it under, as a method's
// is its name — or, when the document gives none, by the route itself.
func deriveRoute(module *resources.Module, endpoint *composition.APIContractEndpoint, owner corerunnable.ServiceOwner, document []byte, method, path, operationID string, derived *derivation) error {
	spelling := corerunnable.Route(method, path)
	words := strings.FieldsFunc(cmp.Or(operationID, spelling), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for i, word := range words {
		words[i] = kebab(word)
	}
	name := cmp.Or(operationID, strings.Join(words, "-"))
	location, err := derived.location(module, endpoint, name, strings.Join(words, "-"))
	if err != nil {
		return err
	}
	pkg, spec, err := corerunnable.PackageFromOpenAPIOperation(document, location, owner, method, path)
	if !derived.admitted(endpoint, spelling, err) {
		return nil
	}
	return derived.record(endpoint, name, pkg, spec, derivedOperation{marker: true, effect: spec.Tool.GetEffect().String()})
}

// location is where one operation's release lives: its directory, named dir,
// and its identity, the release name spelled from words.
func (d *derivation) location(module *resources.Module, endpoint *composition.APIContractEndpoint, dir, words string) (*resources.RunnableLocation, error) {
	relativeDir, err := derivedRelativeDir(d.workspaceDir, module, endpoint, dir)
	if err != nil {
		return nil, err
	}
	return &resources.RunnableLocation{
		Identity: &resources.RunnableIdentity{
			Name:      derivedName(endpoint.Service, endpoint.Endpoint, words),
			Module:    module.Name,
			Workspace: d.index.Workspace,
			Version:   derivedVersion(d.release, endpoint),
		},
		WorkspacePath:       d.workspaceDir,
		RelativeToWorkspace: relativeDir,
	}, nil
}

// admitted sorts one derivation's answer: no operation is an answer, an
// operation the default derivation cannot make is a notice, anything else core
// refuses is a refusal, and only a derived operation is admitted.
func (d *derivation) admitted(endpoint *composition.APIContractEndpoint, subject string, err error) bool {
	if err == nil {
		return true
	}
	notice := errors.Is(err, corerunnable.ErrNotDerivable)
	if notice {
		d.notices = append(d.notices, fmt.Sprintf("%s: %v", subject, err))
	}
	optional := notice || errors.Is(err, corerunnable.ErrNotAnOperation)
	selected := false
	for i := range d.tools {
		if !d.tools[i].matches(endpoint, subject) {
			continue
		}
		selected = true
		reason := fmt.Sprintf("%s tools[%d]: %s: %v", contractSurfacesConfigFile, i, subject, err)
		if optional {
			d.matches[i].notices = appendOnce(d.matches[i].notices, reason)
		} else {
			d.matches[i].refused = true
			d.refusals = append(d.refusals, reason)
		}
	}
	if !optional && !selected {
		d.refusals = append(d.refusals, fmt.Sprintf("%s: %v", subject, err))
	}
	return false
}

func (d *derivation) audience() string {
	if d.publication == nil {
		return ""
	}
	return d.publication.Principal
}

func (s *toolSelection) matches(endpoint *composition.APIContractEndpoint, method string) bool {
	return s.Method == method && (s.Service == "" || s.Service == endpoint.Service) &&
		(s.Endpoint == "" || s.Endpoint == endpoint.Endpoint)
}

// selectTool matches the published spelling, including its REST verb. A
// second listener must never silently extend a previous selection.
func (d *derivation) selectTool(endpoint *composition.APIContractEndpoint, spec *corerunnable.OperationSpec) (string, error) {
	var name string
	for i := range d.tools {
		selection := &d.tools[i]
		if !selection.matches(endpoint, spec.Method) {
			continue
		}
		source := endpoint.Service + "/" + endpoint.Endpoint
		if previous := d.matches[i].source; previous != "" {
			return "", fmt.Errorf("%s tools[%d]: ambiguous method %q on %s and %s, specify service and endpoint", contractSurfacesConfigFile, i, spec.Method, previous, source)
		}
		if name != "" {
			return "", fmt.Errorf("%s tools[%d]: duplicate selection of %s on %s", contractSurfacesConfigFile, i, spec.Method, source)
		}
		d.matches[i].source = source
		if selection.Name != "" {
			spec.Tool.Name = selection.Name
		}
		if selection.Description != "" {
			spec.Tool.Description = selection.Description
		}
		if err := corerunnable.ValidateToolExposure(spec.Tool); err != nil {
			return "", fmt.Errorf("%s tools[%d]: %w", contractSurfacesConfigFile, i, err)
		}
		name = spec.Tool.GetName()
		if previous := d.published[name]; previous != "" {
			return "", fmt.Errorf("%s tools[%d]: duplicate tool name %q for %s and %s", contractSurfacesConfigFile, i, name, previous, spec.Method)
		}
		d.published[name] = spec.Method
	}
	return name, nil
}

// record writes one derived operation into the tree and the index. The
// publication principal is independent of the producer checkout's module name;
// an explicitly declared operation must agree, never be silently rewritten.
func (d *derivation) record(endpoint *composition.APIContractEndpoint, name string, pkg *basev1.RunnablePackage, spec *corerunnable.OperationSpec, origin derivedOperation) error {
	// An unreadable or malformed contract is never absence. A module that
	// authored one and got it wrong must be told so, whatever the operation —
	// turning a schema skew, a bad field or a dangling link into "no module
	// publication applies" would admit exactly the declarations the strict
	// reader exists to refuse.
	if d.publicationErr != nil && !d.publicationAbsent {
		return fmt.Errorf("runnable %s/%s/%s cannot read its owner's module contract: %w", endpoint.Service, endpoint.Endpoint, name, d.publicationErr)
	}
	switch {
	case d.publicationErr == nil:
		// A real contract exists, so the module's publication applies to every
		// operation it serves — including an explicit one. Its destinations are
		// the endpoints it exposes, and its principal is the one audience its
		// credentials are issued to: an explicit audience that differs from it
		// is a conflict in the module's own declarations, not host permission,
		// and is refused rather than reinterpreted.
		if !slices.ContainsFunc(d.publication.Destinations, func(destination modulecontract.Destination) bool {
			return destination.Service == endpoint.Service && destination.Endpoint == endpoint.Endpoint
		}) {
			return fmt.Errorf("module contract does not publish runnable destination %s/%s", endpoint.Service, endpoint.Endpoint)
		}
		if spec.Audience != d.publication.Principal {
			return fmt.Errorf("runnable %s/%s/%s audience %q differs from module contract principal %q", endpoint.Service, endpoint.Endpoint, name, spec.Audience, d.publication.Principal)
		}
	case !origin.explicit:
		// Absent, and this operation's audience was DERIVED.
		// No contract at all, and this operation's audience was DERIVED — core
		// defaults it from ServiceOwner.Audience, which this generation fills
		// from the module publication. With no publication there is no
		// principal to derive from, so the audience would be empty: refuse,
		// naming what is missing.
		return fmt.Errorf("runnable %s/%s/%s derives its audience by default and so needs its owner's module contract: %w", endpoint.Service, endpoint.Endpoint, name, d.publicationErr)
	default:
		// No contract, and the method carries the operation option — which is
		// what core's OperationSpec.Declared marks: the OPTION's presence, not
		// the presence of an audience in it. So the audience is the author's
		// own, read from that option rather than derived from any module
		// principal: a host surface a module reaches without being installed as
		// one. Core does not require it to equal a principal, and requiring a
		// contract here demanded a module identity the module does not have.
		//
		// Core's OperationFromMethod validates the audience before it sets
		// Declared, so an annotated method with an empty audience does not
		// reach here; the check is kept anyway, because this branch is the one
		// place an audience is accepted without a principal to compare it
		// against, and it must not be the one that lets an empty one through.
		//
		// The served-target, scope and lookup checks upstream are unchanged, so
		// an unserved method or a missing paired Lookup still refuses, and the
		// explicit audience and scopes are carried through exactly as core
		// derived them.
		if spec.Audience == "" {
			return fmt.Errorf("runnable %s/%s/%s carries the operation option but declares no audience, and its owner publishes no module contract", endpoint.Service, endpoint.Endpoint, name)
		}
	}
	operation := pkg.GetServiceOperations()[0]
	publishedTool, err := d.selectTool(endpoint, spec)
	if err != nil {
		return err
	}
	packageBytes, err := runnablespkg.CanonicalJSON(pkg)
	if err != nil {
		return fmt.Errorf("%s: cannot encode the derived package: %w", operation.GetOperation(), err)
	}
	operationBytes, err := marshalIndented(newOperationDocument(spec))
	if err != nil {
		return fmt.Errorf("%s: cannot encode the derived operation: %w", operation.GetOperation(), err)
	}

	dir := filepath.Join(endpoint.Service, endpoint.Endpoint, name)
	d.files[filepath.ToSlash(filepath.Join(dir, runnablespkg.PackageFileName))] = append(packageBytes, '\n')
	d.files[filepath.ToSlash(filepath.Join(dir, runnablespkg.OperationFileName))] = operationBytes

	d.origins[pkg.GetIdentity().GetName()] = origin
	d.index.Operations = append(d.index.Operations, runnablespkg.IndexEntry{
		Name:          pkg.GetIdentity().GetName(),
		PublishedTool: publishedTool,
		Version:       pkg.GetIdentity().GetVersion(),
		Digest:        pkg.GetDigest(),
		Service:       endpoint.Service,
		Endpoint:      endpoint.Endpoint,
		Method:        operation.GetOperation(),
		InputMessage:  operation.GetInputMessage(),
		OutputMessage: operation.GetOutputMessage(),
		Path:          filepath.ToSlash(filepath.Join(runnablespkg.DerivedDir, dir)),
	})
	return nil
}

// derivedRelativeDir locates one operation's directory relative to the
// workspace root, which is what a runnable location records.
func derivedRelativeDir(workspaceDir string, module *resources.Module, endpoint *composition.APIContractEndpoint, method string) (string, error) {
	dir := filepath.Join(module.Dir(), filepath.FromSlash(runnablespkg.DerivedDir), endpoint.Service, endpoint.Endpoint, method)
	return filepath.Rel(workspaceDir, dir)
}

// loadPublishedContracts returns the contracts a module published, or nil when
// it exports none.
//
// A module with no interface block exports no endpoint, so it has no method to
// derive from and no catalog to read — zero operations, which is an empty
// index rather than an error, exactly as a module whose methods carry no
// option produces one. A module that DOES declare an interface but has no
// catalog has simply not run the prerequisite, and saying so is more useful
// than an empty index that hides it.
func loadPublishedContracts(module *resources.Module) (*composition.APIContractCatalog, error) {
	catalog, err := composition.LoadAPIContractCatalog(module.Dir())
	if err == nil {
		return catalog, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if module.Interface == nil {
		return nil, nil
	}
	return nil, fmt.Errorf("%w; run `codefly generate contracts` first, so the methods to derive from are published", err)
}

// moduleReleaseVersion is the version a packageable module is released at. A
// module with no package manifest is not packageable yet, which is reported as
// an empty version rather than an error: `generate contracts` exports such a
// module too, and the operations derived from those contracts fall back to a
// digest-derived identity.
func moduleReleaseVersion(module *resources.Module) (string, error) {
	manifest, err := composition.LoadPackageManifest(module.Dir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cli.Warning("module %s has no %s; derived operations carry a contract-digest identity instead of a release version", module.Name, composition.PackageManifestFileName)
			return "", nil
		}
		return "", err
	}
	return manifest.Version, nil
}

// derivedVersion is the release identity a derived package carries.
//
// A module that declares a package manifest is released at its version, and
// that is the version its contracts are published under, so the operations
// derived from them carry it too. A module with no manifest has no release
// version to carry, and the contract's own digest stands in: it is a valid
// semantic version and it changes exactly when the contract does.
//
// Either way the version's only job is to be a valid identity. A binding pins
// the package digest, not the version, because the digest is what a consumer
// actually agreed to — two releases of one module that leave a method's
// contract and policy untouched derive byte-identical packages.
func derivedVersion(release string, endpoint *composition.APIContractEndpoint) string {
	if release != "" {
		return release
	}
	digest := strings.TrimPrefix(endpoint.Digest, "sha256:")
	if len(digest) > 12 {
		digest = digest[:12]
	}
	// The digest is prefixed rather than used bare because a prerelease
	// identifier made only of digits may not carry a leading zero: a contract
	// whose digest begins "0123456789ab" would spell an invalid version, and
	// every method in that module would then be refused for a reason naming
	// the method instead of the version. "contract-" makes the identifier
	// alphanumeric, which exempts it from that rule whatever the digest is.
	return "0.0.0-contract-" + digest
}

// derivedName names the release an operation derives, its words spelled as a
// resource name is (kebab): a method's name, or a route's words, which are
// already. The endpoint is part of it
// because one proto service may be published on both a grpc and a connect
// endpoint: those are two operations reached two ways, and a name that dropped
// the endpoint would give them one identity and two digests.
//
// A release name is at most maxDerivedName characters. A longer one is
// shortened deterministically — a stable prefix and a short digest of the
// whole name — so a long method name never fails generation and two long
// names never collapse into one.
func derivedName(service, endpoint, words string) string {
	return corerunnable.BoundedName(strings.Join([]string{service, endpoint, kebab(words)}, "-"), maxDerivedName, "-")
}

// appendOnce appends value unless the list already holds it.
func appendOnce(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(list, value)
}

// maxDerivedName is the longest release name a RunnableIdentity admits.
const maxDerivedName = 50

// kebab spells a method name the way a resource name is spelled. An acronym
// stays one word: ApplyHTTPText is apply-http-text, not apply-h-t-t-p-text.
func kebab(name string) string {
	var out []rune
	runes := []rune(name)
	for i, r := range runes {
		if unicode.IsUpper(r) && i > 0 {
			previous := runes[i-1]
			if !unicode.IsUpper(previous) || (i+1 < len(runes) && unicode.IsLower(runes[i+1])) {
				out = append(out, '-')
			}
		}
		out = append(out, unicode.ToLower(r))
	}
	return string(out)
}

func methodName(fullMethod string) string {
	return fullMethod[strings.LastIndex(fullMethod, "/")+1:]
}

// publicationEntryExists reports whether the module directory holds a
// module-contract entry, whatever the state of what it points at.
//
// Lstat, not Stat: a dangling symlink IS a declaration the module authored,
// and following it would report the same "not found" that Core's loader
// already reports — which is exactly the conflation this exists to break.
// Confined through os.Root like every other read of a composed module's tree,
// and any failure to observe is read as "present", so an unobservable entry
// refuses rather than passing as absence.
func publicationEntryExists(moduleDir string) bool {
	root, err := os.OpenRoot(moduleDir)
	if err != nil {
		return true
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Lstat(modulecontract.FileName); err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return true
}
