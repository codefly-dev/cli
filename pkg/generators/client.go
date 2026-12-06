// Package generators hosts the codegen entry points shared by the commands
// that produce a codefly library: `generate client` (one contract) and
// `sync solution-sdk` (N contracts aggregated into one library).
package generators

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"

	semver "github.com/Masterminds/semver/v3"
	hopv1 "github.com/codefly-dev/authority/libraries/hop/go/gen/authority/hop/v1"
	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/codefly-dev/cli/pkg/imagedigest"
	coreproto "github.com/codefly-dev/core/companions/proto"
	"github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/languages"
	resources "github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/codefly-dev/core/shared"
	"google.golang.org/protobuf/encoding/protowire"
	googleproto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"gopkg.in/yaml.v3"
)

// defaultFacadeModule is the fallback facade entry-point name — proto.GenerateClient's
// own default when Module is empty.
const defaultFacadeModule = "client"

// localPackageID is the source package/contract-entry-directory identity for
// an entry generated from a live local service rather than a composed module
// package (no producer package to name).
const localPackageID = "local"

// ContractEntry is one API contract a generated library binds: an endpoint's
// catalog entry, the raw contract bytes it points to, the package/module that
// produced it, and this entry's own generation options (a services subset, a
// facade entry-point override).
type ContractEntry struct {
	Endpoint       composition.APIContractEndpoint
	ContractBytes  []byte
	PackageID      string
	PackageVersion string
	ModuleName     string

	// FacadeModuleDefault is the facade plugins' own default entry-point name
	// for this contract (the last non-version segment of its proto package).
	FacadeModuleDefault string

	// ProtoSources, when set, carries the endpoint's original .proto files,
	// which an entry binding its whole contract is generated from instead of
	// the persisted descriptor set. An entry naming Services is generated from
	// its narrowed descriptor set: the sources declare every service.
	ProtoSources []coreproto.Source

	// PythonTargetSources preserves the producer-owned source set when the bindings
	// are generated from a narrowed descriptor instead of the original source bytes.
	PythonTargetSources []coreproto.Source

	// Services restricts this entry to these protobuf service names: the
	// library's contract, catalog, manifest, bindings and facade carry them
	// and the declarations they need, nothing else (see narrowEntries).
	Services []string
	// As overrides this entry's facade entry-point name (default:
	// FacadeModuleDefault, else defaultFacadeModule).
	As string

	// generateFrom, when set, is the descriptor set this entry's bindings are
	// generated from instead of ContractBytes: the library's narrowing, which
	// in an aggregated library also holds what its other entries need from a
	// file they share (see narrowEntries).
	generateFrom []byte
}

// ClientLibraryRequest is one library-generation run: N contract entries
// generated into one output directory, sharing one go.mod/package.json/pyproject.toml
// per language.
type ClientLibraryRequest struct {
	Name       string
	Output     string
	Languages  []languages.Language
	Entries    []ContractEntry
	NoFacade   bool
	Force      bool
	GoModule   string
	NpmPackage string

	// FacadePackages gives every entry's facade and bindings a directory of
	// their own, named after its facade entry-point: in Go the facade is the
	// package go/<module>/ (import <GoModule>/<module>) over go/gen/<module>/,
	// and in TypeScript the bindings sit under src/gen/<module>/ beside the
	// facade at src/. An aggregated library needs it: each Go facade carries
	// its own package clause, so two cannot share go/, and buf writes a
	// binding where its proto file sits in the contract, so two contracts each
	// rooted at an api.proto would write one gen/api binding. The TypeScript
	// entry point is the namespaced barrel either way (writeTypeScriptIndex).
	// Without it the single facade sits at the root, the layout
	// `generate client` has always produced.
	FacadePackages bool
}

// generatedLanguageExport is one languages: entry of library.codefly.yaml.
type generatedLanguageExport struct {
	Name    string
	Path    string
	Exports []string
}

// librarySource is one sources: entry of library.codefly.yaml — the schema
// both `generate client` (always one element) and `sync solution-sdk`
// (one or more) write.
type librarySource struct {
	Package        string   `yaml:"package"`
	Version        string   `yaml:"version"`
	Module         string   `yaml:"module,omitempty"`
	Service        string   `yaml:"service"`
	Endpoint       string   `yaml:"endpoint"`
	ContractDigest string   `yaml:"contract-digest"`
	Services       []string `yaml:"services,omitempty"`
	As             string   `yaml:"as,omitempty"`
}

// GenerateClientLibrary generates a codefly library — generated bindings plus
// a generated facade, per language — from one or more API contract entries,
// into req.Output. Every entry is generated into the same per-language
// directories, sharing one go.mod/package.json/pyproject.toml.
func GenerateClientLibrary(ctx context.Context, req *ClientLibraryRequest) error {
	if len(req.Entries) == 0 {
		return fmt.Errorf("at least one contract entry is required")
	}
	if len(req.Languages) == 0 {
		return fmt.Errorf("--language is required")
	}
	if err := checkContractDiamond(req.Entries); err != nil {
		return err
	}
	// From here on the library is what its entries select: the contract it
	// persists, its catalog, its manifest and its bindings all come from the
	// narrowed entries.
	entries, err := narrowEntries(req.Entries)
	if err != nil {
		return err
	}
	if err = checkFacadeNames(entries); err != nil {
		return err
	}
	openAPICount := 0
	for i := range entries {
		if entries[i].Endpoint.Kind == composition.APIContractKindOpenAPI {
			openAPICount++
		}
	}
	if openAPICount > 0 && len(entries) > 1 {
		return fmt.Errorf("cannot aggregate an OpenAPI contract with other entries in one library")
	}

	existingSources, err := readExistingLibrarySources(req.Output)
	if err != nil {
		return err
	}
	existingByKey := make(map[[3]string]librarySource, len(existingSources))
	for i := range existingSources {
		s := &existingSources[i]
		existingByKey[[3]string{s.Module, s.Service, s.Endpoint}] = *s
	}
	anyDigestChanged := false
	for i := range entries {
		entry := &entries[i]
		key := [3]string{entry.ModuleName, entry.Endpoint.Service, entry.Endpoint.Endpoint}
		prior, ok := existingByKey[key]
		if !ok || prior.ContractDigest == entry.Endpoint.Digest {
			continue
		}
		if !req.Force {
			return fmt.Errorf("library %s already has %s/%s (module %s) at a different contract (digest %s, generating %s); use --force to overwrite",
				req.Name, entry.Endpoint.Service, entry.Endpoint.Endpoint, entry.ModuleName, prior.ContractDigest, entry.Endpoint.Digest)
		}
		anyDigestChanged = true
	}

	// Only carry a previously-declared language forward when every entry this
	// run generated is the same contract that produced it (no digest changed):
	// a --force digest override means at least one contract changed, so a
	// language directory this run does not touch is now stale relative to it
	// and the manifest must stop vouching for it.
	var existingLanguages []generatedLanguageExport
	if !anyDigestChanged {
		existingLanguages, err = readExistingLanguageExports(req.Output)
		if err != nil {
			return err
		}
	}

	pyPackage := strings.ReplaceAll(req.Name, "-", "_")
	version := libraryVersion(req.Output, entries)
	if strings.TrimSpace(version) == "" {
		// Refused before anything is generated, so the library is untouched.
		return fmt.Errorf("library %s declares no version: its producer's version is empty", req.Name)
	}
	for _, lang := range req.Languages {
		if err := checkPackageVersionStampable(lang, filepath.Join(req.Output, string(lang))); err != nil {
			// Refused before anything is generated, so the library is untouched.
			return fmt.Errorf("cannot set the %s client's version: %w", lang, err)
		}
	}

	// Every language is generated before anything under req.Output is
	// touched. The companion runs are what fail — a contract that does not
	// compile, a buf dependency that does not resolve, an image that is not
	// there — and they write only into scratch directories; the library is
	// rewritten from those once all of them have succeeded. A failed run
	// leaves the library exactly as it found it, generated files and
	// hand-written ones alike, as `generate proto` does with its staging tree.
	var staged []*stagedLanguage
	defer func() {
		for _, s := range staged {
			s.remove()
		}
	}()
	for _, lang := range req.Languages {
		if err := ctx.Err(); err != nil {
			return err
		}
		s, genErr := stageLanguage(ctx, lang, filepath.Join(req.Output, string(lang)), entries, !req.NoFacade, req.FacadePackages, req.GoModule)
		if genErr != nil {
			return fmt.Errorf("cannot generate %s client: %w", lang, genErr)
		}
		staged = append(staged, s)
	}

	if err := writeContractFiles(ctx, req.Output, entries); err != nil {
		return fmt.Errorf("cannot write contract: %w", err)
	}

	var langExports []generatedLanguageExport
	for _, s := range staged {
		export, applyErr := s.apply(req.GoModule, req.NpmPackage, pyPackage)
		if applyErr != nil {
			return fmt.Errorf("cannot generate %s client: %w", s.lang, applyErr)
		}
		if err := setPackageVersion(s.lang, s.langDir, version); err != nil {
			return fmt.Errorf("cannot set the %s client's version: %w", s.lang, err)
		}
		langExports = append(langExports, export)
		cli.Info("generated %s client at %s", s.lang, s.langDir)
	}

	langExports = mergeLanguageExports(existingLanguages, langExports, req.Languages)

	if err := writeLibraryManifest(ctx, req.Output, req.Name, version, entries, langExports, !req.NoFacade); err != nil {
		return fmt.Errorf("cannot write %s: %w", resources.LibraryConfigurationName, err)
	}

	cli.Header(1, "Library %s generated at %s", req.Name, req.Output)
	return nil
}

// checkContractDiamond groups entries by protobuf package and errors when a
// package is consumed at more than one contract digest — two producers (or
// two versions of one) claiming the same proto package cannot both be baked
// into one generated library, the same rule pkg/composition/coherence.go
// enforces for shared library majors.
func checkContractDiamond(entries []ContractEntry) error {
	type sighting struct{ digest, module, service, endpoint string }
	byPackage := map[string][]sighting{}
	for i := range entries {
		entry := &entries[i]
		if entry.Endpoint.Kind != composition.APIContractKindProtobuf {
			continue
		}
		byPackage[entry.Endpoint.Package] = append(byPackage[entry.Endpoint.Package], sighting{
			digest: entry.Endpoint.Digest, module: entry.ModuleName, service: entry.Endpoint.Service, endpoint: entry.Endpoint.Endpoint,
		})
	}
	packages := make([]string, 0, len(byPackage))
	for pkg := range byPackage {
		packages = append(packages, pkg)
	}
	sort.Strings(packages)
	for _, pkg := range packages {
		digests := map[string]bool{}
		for _, s := range byPackage[pkg] {
			digests[s.digest] = true
		}
		if len(digests) <= 1 {
			continue
		}
		var b strings.Builder
		fmt.Fprintf(&b, "contract %s is consumed at two versions:", pkg)
		for _, s := range byPackage[pkg] {
			fmt.Fprintf(&b, "\n  %s required by %s/%s/%s", s.digest, s.module, s.service, s.endpoint)
		}
		return fmt.Errorf("%s", b.String())
	}
	return nil
}

// checkFacadeNames refuses two entries generating the same facade entry-point:
// in every language the name is a file (and, with FacadePackages, a package
// directory), so the second would overwrite the first.
func checkFacadeNames(entries []ContractEntry) error {
	seen := map[string]*ContractEntry{}
	for i := range entries {
		entry := &entries[i]
		if entry.Endpoint.Kind != composition.APIContractKindProtobuf {
			continue
		}
		name := entryModuleName(entry)
		if previous, exists := seen[name]; exists {
			return fmt.Errorf("%s/%s/%s and %s/%s/%s both generate the facade %q; give one of them its own name (`as` in api.consumes)",
				previous.ModuleName, previous.Endpoint.Service, previous.Endpoint.Endpoint, entry.ModuleName, entry.Endpoint.Service, entry.Endpoint.Endpoint, name)
		}
		seen[name] = entry
	}
	return nil
}

// stagedLanguage is one language's generated output, held in scratch
// directories until every language of the run has generated, then applied
// to langDir. An OpenAPI contract has no facade to aggregate and is only ever
// generated alone (GenerateClientLibrary refuses to mix it with other
// entries), so a language holds either protobuf entries or one OpenAPI tree.
type stagedLanguage struct {
	lang    languages.Language
	langDir string
	entries []stagedEntry
	openAPI string
	// facadePackages is ClientLibraryRequest.FacadePackages: where apply
	// merges each entry.
	facadePackages bool
}

// stagedEntry is one protobuf contract entry generated into raw, with the
// upstream proto modules it dropped from the output, which the library's own
// dependency declaration must cover.
type stagedEntry struct {
	raw        string
	moduleName string
	mapped     []upstreamProtoModule
}

func (s *stagedLanguage) remove() {
	for _, entry := range s.entries {
		_ = os.RemoveAll(entry.raw)
	}
	if s.openAPI != "" {
		_ = os.RemoveAll(s.openAPI)
	}
}

// stageLanguage runs the companion for every entry of one language, writing
// only into scratch directories. On error it leaves nothing behind.
func stageLanguage(ctx context.Context, lang languages.Language, langDir string, entries []ContractEntry, facade, facadePackages bool, goModule string) (_ *stagedLanguage, err error) {
	staged := &stagedLanguage{lang: lang, langDir: langDir, facadePackages: facadePackages}
	defer func() {
		if err != nil {
			staged.remove()
		}
	}()
	if len(entries) == 1 && entries[0].Endpoint.Kind == composition.APIContractKindOpenAPI {
		staged.openAPI, err = stageOpenAPIEntry(ctx, lang, langDir, &entries[0], goModule)
		return staged, err
	}
	switch lang {
	case languages.GO, languages.TYPESCRIPT, languages.PYTHON:
	default:
		return nil, fmt.Errorf("language %s is not supported for client generation", lang)
	}
	goBindings := linkedGoBindings()
	if lang == languages.GO {
		required, readErr := libraryGoRequirements(langDir)
		if readErr != nil {
			return nil, readErr
		}
		goBindings = append(goBindings, required...)
	}
	for i := range entries {
		entry := &entries[i]
		generated, genErr := stageProtobufEntry(ctx, lang, entry, facade, goBindings)
		if genErr != nil {
			return nil, fmt.Errorf("entry %s/%s/%s: %w", entry.ModuleName, entry.Endpoint.Service, entry.Endpoint.Endpoint, genErr)
		}
		staged.entries = append(staged.entries, generated)
	}
	return staged, nil
}

// apply rewrites langDir from the staged output: it wipes langDir's generated
// content once, merges each entry in — so N entries land in one gen/ tree
// with one facade file per entry, sharing one scaffold — and finalizes the
// scaffold. What the wipe spares (hand-written files, a hand-edited
// scaffold) is the wipe's own rule; staging only decides when it runs.
func (s *stagedLanguage) apply(goModule, npmPackage, pyPackage string) (generatedLanguageExport, error) {
	if err := os.MkdirAll(s.langDir, 0o755); err != nil {
		return generatedLanguageExport{}, err
	}
	if s.openAPI != "" {
		return applyOpenAPILibrary(s.lang, s.langDir, s.openAPI, goModule, npmPackage)
	}
	pkgDir := filepath.Join(s.langDir, pyPackage)
	var wipeErr error
	switch s.lang {
	case languages.GO:
		wipeErr = wipeGoLibrary(s.langDir)
	case languages.TYPESCRIPT:
		wipeErr = wipeTypeScriptLibrary(s.langDir)
	case languages.PYTHON:
		wipeErr = wipePythonLibrary(pkgDir)
	}
	if wipeErr != nil {
		return generatedLanguageExport{}, wipeErr
	}

	var mapped []upstreamProtoModule
	for _, entry := range s.entries {
		var mergeErr error
		switch s.lang {
		case languages.GO:
			mergeErr = mergeGoEntry(s.langDir, entry.raw, entry.moduleName, goModule, s.facadePackages)
		case languages.TYPESCRIPT:
			mergeErr = mergeTypeScriptEntry(s.langDir, entry.raw, entry.moduleName, s.facadePackages)
		case languages.PYTHON:
			mergeErr = mergePythonEntry(pkgDir, entry.raw, entry.moduleName, pyPackage)
		}
		if mergeErr != nil {
			return generatedLanguageExport{}, mergeErr
		}
		mapped = append(mapped, entry.mapped...)
	}

	switch s.lang {
	case languages.GO:
		return finalizeGoLibrary(s.langDir, goModule)
	case languages.TYPESCRIPT:
		return finalizeTypeScriptLibrary(s.langDir, npmPackage)
	default:
		return finalizePythonLibrary(s.langDir, pyPackage, pythonPackagesFor(mapped))
	}
}

// stageProtobufEntry generates one contract entry into a scratch directory of
// its own, which the caller owns once this returns without error.
func stageProtobufEntry(ctx context.Context, lang languages.Language, entry *ContractEntry, facade bool, goBindings []string) (_ stagedEntry, err error) {
	contract := entry.ContractBytes
	if entry.generateFrom != nil {
		contract = entry.generateFrom
	}
	var set descriptorpb.FileDescriptorSet
	if err = googleproto.Unmarshal(contract, &set); err != nil {
		return stagedEntry{}, fmt.Errorf("cannot parse contract descriptor set: %w", err)
	}
	raw, err := os.MkdirTemp("", "codefly-client-raw")
	if err != nil {
		return stagedEntry{}, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(raw)
		}
	}()

	moduleName := entryModuleName(entry)
	req := coreproto.ClientRequest{
		Language:    lang,
		Destination: raw,
		Module:      moduleName,
		Services:    entry.Services,
		Facade:      facade,
		GoRequires:  goBindings,
	}
	var mapped []upstreamProtoModule
	if len(entry.ProtoSources) > 0 && !vendorsUpstreamModules(entry.ProtoSources, &set, lang, goBindings...) {
		// Generated from sources, buf compiles only the entry's own files: the
		// shared modules it imports are left to their distributions, exactly as
		// when they are marked as imports below. A service that vendors an
		// upstream module's files under its own proto tree (codefly/base,
		// authority/hop) takes the descriptor path instead, where those files
		// are marked as imports: compiled as sources they would be emitted
		// again beside the module that owns them, and a binary linking both
		// panics at init on the duplicate registration.
		req.Sources = entry.ProtoSources
		mapped = upstreamModulesIn(&set, lang)
	} else {
		image, marked, markErr := markUpstreamModulesAsImports(&set, lang)
		if markErr != nil {
			return stagedEntry{}, fmt.Errorf("cannot prepare contract descriptor set: %w", markErr)
		}
		req.DescriptorSet = image
		if lang == languages.PYTHON && facade {
			req.TargetFiles, err = targetFilesForEndpoint(&set, entry)
			if err != nil {
				return stagedEntry{}, err
			}
		}
		mapped = marked
	}
	if err = coreproto.GenerateClient(ctx, req); err != nil {
		return stagedEntry{}, err
	}
	return stagedEntry{raw: raw, moduleName: moduleName, mapped: mapped}, nil
}

// entryModuleName is the facade entry-point name proto.GenerateClient uses
// for entry: its own As override, else the facade plugin's own default, else
// the generic fallback.
func entryModuleName(entry *ContractEntry) string {
	if entry.As != "" {
		return entry.As
	}
	if entry.FacadeModuleDefault != "" {
		return entry.FacadeModuleDefault
	}
	return defaultFacadeModule
}

// upstreamProtoModule is a shared proto module a persisted contract carries
// among its imports and that already ships canonical bindings of its own.
//
// A module's files are identified by both their path prefix and their proto
// package, never the path alone: a module that keeps its own .proto under one
// of these directories (a vendored copy is the common reason) still declares
// its own package, and marking such a file as an import would silently drop
// the bindings this run exists to produce. A sub-package of the module's own
// counts as the module's, which covers both protovalidate's buf.validate.priv
// and google/protobuf/compiler/plugin.proto (package google.protobuf.compiler,
// a well-known type buf itself resolves from the protobuf runtime).
type upstreamProtoModule struct {
	pathPrefix   string
	protoPackage string

	// bufModule, when non-zero, names the buf.build module publishing these
	// files. The Go template's managed-mode go_package_prefix.except list names
	// the same module, so stamping the identity onto the image keeps their
	// go_package pointing at the canonical Go package instead of being
	// rewritten to the generated library's own path.
	bufModule bufModuleName

	// pythonPackage is the PyPI distribution shipping these bindings, which the
	// generated library must depend on once it stops carrying its own copy.
	// Empty for the well-known types: protobuf itself ships them, and the
	// scaffold already depends on protobuf.
	pythonPackage string
}

// bufModuleName is buf.alpha.module.v1.ModuleName — the module identity buf
// reads off an image file to resolve managed mode's except list.
type bufModuleName struct {
	remote     string
	owner      string
	repository string
}

func (n bufModuleName) isZero() bool { return n.repository == "" }

// identity renders the name the way buf's managed-mode except list spells it.
func (n bufModuleName) identity() string {
	return n.remote + "/" + n.owner + "/" + n.repository
}

// googleapisPyPI ships google/api, google/rpc and google/type. buf/validate
// has no PyPI distribution: `protovalidate` imports buf.validate without
// shipping it (1.x) or ships it under its own package (2.x). The proto
// companion's Python plugin drops an import used only for an option, which is
// all a client ever makes of buf/validate, so the bindings never import it.
const googleapisPyPI = "googleapis-common-protos"

var (
	googleapisModule    = bufModuleName{remote: "buf.build", owner: "googleapis", repository: "googleapis"}
	protovalidateModule = bufModuleName{remote: "buf.build", owner: "bufbuild", repository: "protovalidate"}
)

// upstreamProtoModules are the shared proto modules buf must never vendor
// into a generated library: a local copy registers a proto file the consumer's
// upstream module registers too, and both Go's and Python's registries abort
// on the duplicate. Vendoring is only ever correct for the module's own
// first-party protos.
//
// Go and Python resolve a dropped file to its upstream package because their
// generated bindings reference it by an absolute path — a rewritten go_package
// for Go, an untouched `from buf.validate import ...` for Python (only the
// roots actually present in the generated tree get rewritten under the
// library's own package). TypeScript cannot: protobuf-es emits a relative
// import of the dependency's own generated file, which no npm package can
// satisfy, so TypeScript keeps its local copies.
var upstreamProtoModules = []upstreamProtoModule{
	{pathPrefix: "google/protobuf/", protoPackage: "google.protobuf"},
	{pathPrefix: "google/api/", protoPackage: "google.api", bufModule: googleapisModule, pythonPackage: googleapisPyPI},
	{pathPrefix: "google/rpc/", protoPackage: "google.rpc", bufModule: googleapisModule, pythonPackage: googleapisPyPI},
	{pathPrefix: "google/type/", protoPackage: "google.type", bufModule: googleapisModule, pythonPackage: googleapisPyPI},
	{pathPrefix: "buf/validate/", protoPackage: "buf.validate", bufModule: protovalidateModule},
}

// buf marks a file that an image carries only to resolve imports with
// buf.alpha.image.v1.ImageFileExtension.is_import, and records which buf
// module it came from in module_info: an extension of FileDescriptorProto at
// field 8042, carrying is_import at field 1 and module_info at field 2, whose
// own name field 1 is a ModuleName of remote, owner and repository.
const (
	bufImageFileExtensionField   = 8042
	bufImageFileIsImportField    = 1
	bufImageFileModuleInfoField  = 2
	bufModuleInfoNameField       = 1
	bufModuleNameRemoteField     = 1
	bufModuleNameOwnerField      = 2
	bufModuleNameRepositoryField = 3
)

// markUpstreamModulesAsImports returns set re-serialized as a buf image whose
// upstream-module files are marked as imports — each stamped with its buf
// module identity when it has one — along with the distinct modules it marked.
// set itself is left untouched: callers keep reading the parsed contract after
// this returns.
//
// A persisted contract is a plain FileDescriptorSet — `generate contracts`
// builds it with `buf build --as-file-descriptor-set`, which deliberately drops
// buf's image extensions — so buf treats every file it carries as a generation
// target and emits local bindings for the imports too. That is wrong twice
// over. For the well-known types it puts one Go package per type (descriptorpb,
// durationpb, ...) in a single gen/google/protobuf directory, which the
// compiler rejects outright. For googleapis and protovalidate it compiles, but
// registers files the upstream modules also register: a consumer that links
// both — anything using buf.build/go/protovalidate, say — panics in init on a
// duplicate registration of buf/validate/validate.proto.
func markUpstreamModulesAsImports(set *descriptorpb.FileDescriptorSet, lang languages.Language) ([]byte, []upstreamProtoModule, error) {
	image, ok := googleproto.Clone(set).(*descriptorpb.FileDescriptorSet)
	if !ok {
		return nil, nil, fmt.Errorf("cannot copy contract descriptor set")
	}
	var marked []upstreamProtoModule
	seen := map[string]bool{}
	for _, file := range image.GetFile() {
		module, found := upstreamModuleFor(file, lang)
		if !found {
			continue
		}
		message := file.ProtoReflect()
		unknown := append(protoreflect.RawFields(nil), message.GetUnknown()...)
		message.SetUnknown(append(unknown, bufImageFileExtension(&module)...))
		if key := module.bufModule.identity(); !seen[key] {
			seen[key] = true
			marked = append(marked, module)
		}
	}
	data, err := googleproto.Marshal(image)
	if err != nil {
		return nil, nil, err
	}
	return data, marked, nil
}

// linkedGoBindings are the Go packages a generated Go library imports rather
// than owns because a Go module publishes them: the hop's policy option, whose
// bindings this CLI links to read method policies. A contract file declaring
// that go_package is the hop's own file, vendored to compile, so the library
// imports it from there instead of registering a second copy (core's
// ClientRequest.GoRequires). Read from the linked descriptor, never retyped.
func linkedGoBindings() []string {
	options, _ := hopv1.File_authority_hop_v1_policy_proto.Options().(*descriptorpb.FileOptions)
	importPath, _, _ := strings.Cut(options.GetGoPackage(), ";")
	if importPath == "" {
		return nil
	}
	return []string{importPath}
}

// The generated Go library owns its go.mod. Its required modules can supply
// canonical bindings for imported contract files, even when those sources
// were vendored to make the service contract independently compilable.
func libraryGoRequirements(dir string) ([]string, error) {
	name := filepath.Join(dir, "go.mod")
	data, err := os.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file, err := modfile.Parse(name, data, nil)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(file.Require))
	for _, r := range file.Require {
		paths = append(paths, r.Mod.Path)
	}
	return paths, nil
}

// vendorsUpstreamModules is whether any of sources is a file of an upstream
// proto module (by its path and package in set): a vendored copy, which must
// be generated as an import, never as the library's own file.
func vendorsUpstreamModules(sources []coreproto.Source, set *descriptorpb.FileDescriptorSet, lang languages.Language, goBindings ...string) bool {
	own := make(map[string]bool, len(sources))
	for _, source := range sources {
		own[filepath.ToSlash(source.Path)] = true
	}
	for _, file := range set.GetFile() {
		if !own[file.GetName()] {
			continue
		}
		if coreproto.IsForeignFile(file, lang, goBindings...) {
			return true
		}
		if _, found := upstreamModuleFor(file, lang); found {
			return true
		}
	}
	return false
}

// upstreamModulesIn is the set of upstream proto modules set's files belong
// to, once each.
func upstreamModulesIn(set *descriptorpb.FileDescriptorSet, lang languages.Language) []upstreamProtoModule {
	var modules []upstreamProtoModule
	seen := map[string]bool{}
	for _, file := range set.GetFile() {
		module, found := upstreamModuleFor(file, lang)
		if found && !seen[module.bufModule.identity()] {
			seen[module.bufModule.identity()] = true
			modules = append(modules, module)
		}
	}
	return modules
}

// upstreamModuleFor is the upstream module file belongs to when lang resolves
// that module from its distribution (TypeScript keeps local copies of every
// module but the well-known types).
func upstreamModuleFor(file *descriptorpb.FileDescriptorProto, lang languages.Language) (upstreamProtoModule, bool) {
	module, found := matchUpstreamModule(file)
	if !found || (!module.bufModule.isZero() && lang == languages.TYPESCRIPT) {
		return upstreamProtoModule{}, false
	}
	return module, true
}

// matchUpstreamModule is the upstream module file belongs to, by its path and
// its package, whatever the language.
func matchUpstreamModule(file *descriptorpb.FileDescriptorProto) (upstreamProtoModule, bool) {
	for _, module := range upstreamProtoModules {
		if !strings.HasPrefix(file.GetName(), module.pathPrefix) {
			continue
		}
		pkg := file.GetPackage()
		if pkg == module.protoPackage || strings.HasPrefix(pkg, module.protoPackage+".") {
			return module, true
		}
	}
	return upstreamProtoModule{}, false
}

func bufImageFileExtension(module *upstreamProtoModule) []byte {
	extension := protowire.AppendVarint(protowire.AppendTag(nil, bufImageFileIsImportField, protowire.VarintType), 1)
	if !module.bufModule.isZero() {
		name := protowire.AppendString(protowire.AppendTag(nil, bufModuleNameRemoteField, protowire.BytesType), module.bufModule.remote)
		name = protowire.AppendString(protowire.AppendTag(name, bufModuleNameOwnerField, protowire.BytesType), module.bufModule.owner)
		name = protowire.AppendString(protowire.AppendTag(name, bufModuleNameRepositoryField, protowire.BytesType), module.bufModule.repository)
		info := protowire.AppendBytes(protowire.AppendTag(nil, bufModuleInfoNameField, protowire.BytesType), name)
		extension = protowire.AppendBytes(protowire.AppendTag(extension, bufImageFileModuleInfoField, protowire.BytesType), info)
	}
	return protowire.AppendBytes(protowire.AppendTag(nil, bufImageFileExtensionField, protowire.BytesType), extension)
}

// pythonPackagesFor is the set of PyPI distributions the modules dropped from
// a Python library must now be resolved from.
func pythonPackagesFor(modules []upstreamProtoModule) []string {
	var packages []string
	seen := map[string]bool{}
	for _, module := range modules {
		if module.pythonPackage == "" || seen[module.pythonPackage] {
			continue
		}
		seen[module.pythonPackage] = true
		packages = append(packages, module.pythonPackage)
	}
	sort.Strings(packages)
	return packages
}

// targetFilesForEndpoint intersects the descriptor with the producer's source set.
// A descriptor-only catalog identifies owned packages by its service rows.
func targetFilesForEndpoint(set *descriptorpb.FileDescriptorSet, entry *ContractEntry) ([]string, error) {
	sources := entry.PythonTargetSources
	if sources == nil {
		sources = entry.ProtoSources
	}
	owned := map[string]bool{}
	for _, source := range sources {
		owned[filepath.ToSlash(source.Path)] = true
	}
	endpoint := entry.Endpoint
	packages := map[string]bool{}
	if endpoint.Package != "" || len(endpoint.Services) == 0 {
		packages[endpoint.Package] = true
	} else {
		for _, service := range ServedServices(endpoint.Services) {
			packages[string(protoreflect.FullName(service.FullName).Parent())] = true
		}
	}
	// The companion strips custom options. Only data types reachable from the
	// service signatures need bindings, even when the producer owns its options.
	var needed map[string]*keptFile
	if len(endpoint.Services) > 0 {
		graph := newNarrowing()
		graph.ignoreOptions = true
		if err := graph.index(set, entryLabel(entry)); err != nil {
			return nil, err
		}
		graph.selectServices(ServedServices(endpoint.Services))
		if err := graph.close(); err != nil {
			return nil, err
		}
		needed = graph.kept
	}
	var files []string
	for _, f := range set.GetFile() {
		if (needed != nil && needed[f.GetName()] == nil) || coreproto.IsForeignFile(f, languages.PYTHON) {
			continue
		}
		if (len(owned) > 0 && owned[f.GetName()]) || (len(owned) == 0 && packages[f.GetPackage()]) {
			files = append(files, f.GetName())
		}
	}
	sort.Strings(files)
	return files, nil
}

// readExistingLibrarySources reads the sources: entries an existing
// libraries/<name>/library.codefly.yaml already declares, if any.
func readExistingLibrarySources(outputDir string) ([]librarySource, error) {
	data, err := os.ReadFile(filepath.Join(outputDir, resources.LibraryConfigurationName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		Sources []librarySource `yaml:"sources"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("cannot parse existing %s: %w", resources.LibraryConfigurationName, err)
	}
	return doc.Sources, nil
}

// readExistingLanguageExports reads the languages: entries an existing
// libraries/<name>/library.codefly.yaml already declares, if any.
func readExistingLanguageExports(outputDir string) ([]generatedLanguageExport, error) {
	data, err := os.ReadFile(filepath.Join(outputDir, resources.LibraryConfigurationName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		Languages []generatedLanguageExport `yaml:"languages"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("cannot parse existing %s: %w", resources.LibraryConfigurationName, err)
	}
	return doc.Languages, nil
}

// libraryVersion is the version a generated library carries, in its
// library.codefly.yaml and in every language's package manifest: the
// producer's own declared version for a single contract (the composed module
// package's, or the local service's), and an aggregated library's existing
// top-level version, since no one producer's version is its own.
//
// A generation never moves that version backwards. A library already declares
// one, in its manifest and in the package manifests a release stamped or a
// person bumped, and consumers depend on it: a local service still at 0.0.0
// regenerating a client published as 0.0.1 keeps 0.0.1. The producer's version
// it was generated from stays recorded exactly, per source.
func libraryVersion(outputDir string, entries []ContractEntry) string {
	producer := entries[0].PackageVersion
	if len(entries) > 1 {
		producer = existingTopVersion(outputDir)
	}
	if strings.TrimSpace(producer) == "" {
		return producer // refused by the caller: a producer with no version
	}
	version := normalVersion(producer)
	for _, existing := range existingLibraryVersions(outputDir) {
		version = laterVersion(version, existing)
	}
	if len(entries) == 1 && version != normalVersion(producer) {
		// A producer behind the library: a rolled-back pin, or a local service
		// that never versions. The label stays; the content is the producer's.
		cli.Warning("library %s keeps version %s: its producer is at %s, which is behind what the library already declares (sources[].version records %s)",
			filepath.Base(outputDir), version, producer, producer)
	}
	return version
}

// existingLibraryVersions is every version outputDir's library already
// declares: its manifest's, and each language package manifest's.
func existingLibraryVersions(outputDir string) []string {
	var versions []string
	if top := readTopVersion(outputDir); top != "" {
		versions = append(versions, top)
	}
	for _, lang := range []languages.Language{languages.TYPESCRIPT, languages.PYTHON} {
		if declared, ok := declaredPackageVersion(lang, filepath.Join(outputDir, string(lang))); ok {
			versions = append(versions, declared)
		}
	}
	return versions
}

// declaredPackageVersion is the version langDir's package manifest declares,
// as written.
func declaredPackageVersion(lang languages.Language, langDir string) (string, bool) {
	path, ok := packageManifest(lang, langDir)
	if !ok {
		return "", false
	}
	data, err := os.ReadFile(path) //nolint:gosec // the library's own package manifest
	if err != nil {
		return "", false
	}
	start, end, err := locatePackageVersion(lang, path, data)
	if err != nil {
		return "", false
	}
	return strings.Trim(string(data[start:end]), `"'`), true
}

// setPackageVersion stamps version into langDir's package manifest, unless
// the manifest declares one this command cannot order (unorderedPackageVersion),
// which it leaves as it is and says so.
func setPackageVersion(lang languages.Language, langDir, version string) error {
	if declared, unordered := unorderedPackageVersion(lang, langDir); unordered {
		cli.Warning("the %s client declares version %q, which is not a semantic version this command can order against %s; it is left as it is", lang, declared, version)
		return nil
	}
	return stampPackageVersion(lang, langDir, version)
}

// unorderedPackageVersion is a version langDir's package manifest declares
// that is not a semantic version — a PEP 440 0.3.0.post1 or 1.0.0a1 — which
// this command cannot order against the library's, so it never rewrites it:
// a rewrite could move the package backwards.
func unorderedPackageVersion(lang languages.Language, langDir string) (string, bool) {
	declared, ok := declaredPackageVersion(lang, langDir)
	if !ok {
		return "", false
	}
	_, err := semver.NewVersion(declared)
	return declared, err != nil
}

// laterVersion is the later of two versions, written in its normal form (a
// loose 1.2 or v1.2.0 is 1.2.0), so a declaration's spelling is never copied
// into every manifest. current, as it is, when it is not a version, and
// current when candidate is not: an unreadable declaration never replaces a
// readable one.
func laterVersion(current, candidate string) string {
	c, err := semver.NewVersion(current)
	if err != nil {
		return current
	}
	if k, err := semver.NewVersion(candidate); err == nil && k.GreaterThan(c) {
		return k.String()
	}
	return c.String()
}

// normalVersion is version in its normal form, or as it is when it is not one.
func normalVersion(version string) string {
	if v, err := semver.NewVersion(version); err == nil {
		return v.String()
	}
	return version
}

// existingTopVersion reads an existing manifest's top-level version:, or
// "0.1.0" when there is none to read — the seed for a brand new aggregated
// library, which (unlike a single-entry generate client library) has no one
// producer version to inherit.
func existingTopVersion(outputDir string) string {
	if version := readTopVersion(outputDir); version != "" {
		return version
	}
	return "0.1.0"
}

// readTopVersion is an existing manifest's top-level version:, empty when
// there is none.
func readTopVersion(outputDir string) string {
	data, err := os.ReadFile(filepath.Join(outputDir, resources.LibraryConfigurationName))
	if err != nil {
		return ""
	}
	var doc struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return ""
	}
	return doc.Version
}

// mergeLanguageExports combines this run's freshly generated exports with an
// existing manifest's, so requesting a subset of languages (e.g. --language
// go to refresh just one binding) does not silently drop the declaration of
// languages generated by an earlier run and left untouched by this one.
func mergeLanguageExports(existing, fresh []generatedLanguageExport, requested []languages.Language) []generatedLanguageExport {
	requestedNames := make(map[string]bool, len(requested))
	for _, l := range requested {
		requestedNames[string(l)] = true
	}
	merged := make([]generatedLanguageExport, 0, len(existing)+len(fresh))
	seen := make(map[string]bool, len(existing)+len(fresh))
	for _, e := range fresh {
		merged = append(merged, e)
		seen[e.Name] = true
	}
	for _, e := range existing {
		if requestedNames[e.Name] || seen[e.Name] {
			continue
		}
		merged = append(merged, e)
		seen[e.Name] = true
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Name < merged[j].Name })
	return merged
}

// writeContractFiles writes a generated library's contract/ directory: one
// flat contract.binpb|openapi.json + catalog.codefly.json for a single entry
// (the `generate client` shape), or one such pair per entry under its own
// subdirectory when aggregating more than one (sync solution-sdk).
func writeContractFiles(ctx context.Context, outputDir string, entries []ContractEntry) error {
	contractRoot := filepath.Join(outputDir, "contract")
	if err := os.RemoveAll(contractRoot); err != nil {
		return err
	}
	if len(entries) == 1 {
		return writeOneContractDir(ctx, contractRoot, &entries[0])
	}
	for i := range entries {
		entry := &entries[i]
		dir := filepath.Join(contractRoot, contractEntryDirName(entry))
		if err := writeOneContractDir(ctx, dir, entry); err != nil {
			return err
		}
	}
	return nil
}

func contractEntryDirName(entry *ContractEntry) string {
	module := entry.ModuleName
	if module == "" {
		module = localPackageID
	}
	return fmt.Sprintf("%s-%s-%s", module, entry.Endpoint.Service, entry.Endpoint.Endpoint)
}

func writeOneContractDir(ctx context.Context, contractDir string, entry *ContractEntry) error {
	if err := os.MkdirAll(contractDir, 0o755); err != nil {
		return err
	}
	filename := "contract.binpb"
	if entry.Endpoint.Kind == composition.APIContractKindOpenAPI {
		filename = "openapi.json"
	}
	if err := shared.WriteFileAtomic(ctx, filepath.Join(contractDir, filename), entry.ContractBytes, 0o644); err != nil {
		return err
	}

	// The catalog describes the contract persisted beside it, which --services
	// narrows; the manifest's contract-digest stays the producer's.
	catalogEntry := entry.Endpoint
	catalogEntry.Path = filename
	catalogEntry.Digest = composition.APIContractDigest(entry.ContractBytes)
	packageID := entry.PackageID
	if packageID == "" {
		packageID = localPackageID
	}
	catalog := &composition.APIContractCatalog{
		Schema:    composition.APIContractCatalogSchema,
		Package:   packageID,
		Version:   entry.PackageVersion,
		Endpoints: []composition.APIContractEndpoint{catalogEntry},
	}
	if err := catalog.Validate(); err != nil {
		return fmt.Errorf("generated catalog is invalid: %w", err)
	}
	data, err := catalog.CanonicalBytes()
	if err != nil {
		return err
	}
	return shared.WriteFileAtomic(ctx, filepath.Join(contractDir, "catalog.codefly.json"), data, 0o644)
}

// writeLibraryManifest writes library.codefly.yaml. It is written directly
// (not through resources.Library, whose fields are a subset of this schema)
// so the sources: and generated-by: provenance survives; resources.Library
// still loads the file fine, since a plain YAML decode ignores fields it does
// not declare.
func writeLibraryManifest(ctx context.Context, outputDir, name, version string, entries []ContractEntry, langExports []generatedLanguageExport, facade bool) error {
	type languageEntry struct {
		Name    string   `yaml:"name"`
		Path    string   `yaml:"path"`
		Exports []string `yaml:"exports"`
	}
	// generated-by names what produced the bytes, by content: the companion
	// image by digest and whether the facade ran. It never names the CLI's own
	// version, so a CLI release that generates the same bytes regenerates
	// nothing downstream.
	type generatedByEntry struct {
		Companion string `yaml:"companion,omitempty"`
		Facade    bool   `yaml:"facade"`
	}
	type manifest struct {
		Kind        string           `yaml:"kind"`
		Name        string           `yaml:"name"`
		Version     string           `yaml:"version"`
		Languages   []languageEntry  `yaml:"languages"`
		Sources     []librarySource  `yaml:"sources"`
		GeneratedBy generatedByEntry `yaml:"generated-by"`
	}

	languageEntries := make([]languageEntry, 0, len(langExports))
	for _, export := range langExports {
		languageEntries = append(languageEntries, languageEntry(export))
	}

	sources := make([]librarySource, 0, len(entries))
	for i := range entries {
		entry := &entries[i]
		packageID := entry.PackageID
		if packageID == "" {
			packageID = localPackageID
		}
		sources = append(sources, librarySource{
			Package:        packageID,
			Version:        entry.PackageVersion,
			Module:         entry.ModuleName,
			Service:        entry.Endpoint.Service,
			Endpoint:       entry.Endpoint.Endpoint,
			ContractDigest: entry.Endpoint.Digest,
			Services:       protobufServiceNames(entry.Endpoint.Services),
			As:             entry.As,
		})
	}

	companion := companionUsed(ctx)

	doc := manifest{
		Kind:      "library",
		Name:      name,
		Version:   version,
		Languages: languageEntries,
		Sources:   sources,
		GeneratedBy: generatedByEntry{
			Companion: companion,
			Facade:    facade && anyProtobuf(entries),
		},
	}

	data, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	return shared.WriteFileAtomic(ctx, filepath.Join(outputDir, resources.LibraryConfigurationName), data, 0o644)
}

// The seams companionUsed reads the run's companion through; tests replace them.
var (
	dockerEngineRunning = dockerrun.DockerEngineRunning
	publishedDigest     = imagedigest.Published
)

// companionUsed is the proto companion that generated this library, by tag and
// digest, name:tag@sha256:..., so the record names the bytes that produced the
// output rather than a tag a registry can repoint (codefly-dev/cli#1275).
//
// The digest is the one the registry serves for the tag, the same on every
// machine, and it is recorded only when the image the daemon ran is that one
// (imagedigest.Published), checked right after the run. A companion built or
// retagged locally has a repository digest of its own on the containerd image
// store, which no registry serves, so it is never recorded.
//
// The companion runs in Docker whenever the engine is up. Without one, its
// tools ran on the host and no image produced the output. That, and an image
// the registry does not serve as it is, record the tag alone and say why.
func companionUsed(ctx context.Context) string {
	image, err := coreproto.CompanionImage(ctx)
	if err != nil {
		return ""
	}
	if image.Digest != "" {
		return image.FullName()
	}
	reference := image.FullName()
	if !dockerEngineRunning(ctx) {
		cli.Warning("recording the proto companion %s by tag only: no Docker engine, so the host's tools generated this library", reference)
		return reference
	}
	digest, err := publishedDigest(ctx, reference)
	if err != nil {
		cli.Warning("recording the proto companion %s by tag only: %v", reference, err)
		return reference
	}
	return reference + "@" + digest
}

func anyProtobuf(entries []ContractEntry) bool {
	for i := range entries {
		if entries[i].Endpoint.Kind == composition.APIContractKindProtobuf {
			return true
		}
	}
	return false
}

// ReadCatalogContractBytes reads an entry's contract file off disk and
// verifies it still matches the catalog's recorded digest, so a corrupted or
// stale contract file never silently gets baked into a generated library.
func ReadCatalogContractBytes(moduleDir string, entry *composition.APIContractEndpoint) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(moduleDir, filepath.FromSlash(entry.Path)))
	if err != nil {
		return nil, fmt.Errorf("cannot read contract file %s: %w", entry.Path, err)
	}
	if digest := composition.APIContractDigest(data); digest != entry.Digest {
		return nil, fmt.Errorf("contract file %s digest %s does not match catalog digest %s", entry.Path, digest, entry.Digest)
	}
	return data, nil
}

// DefaultFacadeModuleName replicates the facade plugins' own default (the
// last non-version segment of the proto package), so the CLI knows the exact
// facade file name it must locate after generation without forcing the user
// to pass a module-name override. Empty for an OpenAPI contract, which has no
// facade.
func DefaultFacadeModuleName(entry *composition.APIContractEndpoint) string {
	if entry.Kind != composition.APIContractKindProtobuf {
		return ""
	}
	segments := strings.Split(entry.Package, ".")
	for len(segments) > 1 && isProtoVersionSegment(segments[len(segments)-1]) {
		segments = segments[:len(segments)-1]
	}
	if len(segments) == 0 {
		return ""
	}
	return segments[len(segments)-1]
}

func isProtoVersionSegment(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	for _, r := range s[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func protobufServiceNames(services []composition.APIContractService) []string {
	if len(services) == 0 {
		return nil
	}
	names := make([]string, len(services))
	for i, s := range services {
		names[i] = s.Name
	}
	return names
}
