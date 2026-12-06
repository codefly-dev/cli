package generators

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	hopv1 "github.com/codefly-dev/authority/libraries/hop/go/gen/authority/hop/v1"
	coreproto "github.com/codefly-dev/core/companions/proto"
	"github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/languages"
	"google.golang.org/protobuf/encoding/protowire"
	googleproto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// TestMarkUpstreamModulesAsImportsForGo pins which files of a persisted
// contract buf is told not to generate for, and which buf module each is
// attributed to: the well-known types, googleapis and protovalidate all ship
// canonical Go packages, so a local copy is at best dead code and at worst a
// second registration of a proto file the consumer's upstream module already
// registered. The module identity is what makes the go_package survive: the Go
// template's managed mode excepts exactly these two modules, so the module's
// own bindings import them from upstream rather than from a path in the
// generated library that no longer exists.
//
// A file living under google/protobuf/ but declaring the module's own package
// is the module's, not a well-known type — a vendored copy of the well-known
// types puts real files at those paths, and it is the package that tells the
// two apart.
func TestMarkUpstreamModulesAsImportsForGo(t *testing.T) {
	set := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    googleproto.String("google/protobuf/timestamp.proto"),
				Package: googleproto.String("google.protobuf"),
			},
			{
				Name:    googleproto.String("google/protobuf/compiler/plugin.proto"),
				Package: googleproto.String("google.protobuf.compiler"),
			},
			{
				Name:    googleproto.String("google/api/annotations.proto"),
				Package: googleproto.String("google.api"),
			},
			{
				Name:    googleproto.String("google/rpc/status.proto"),
				Package: googleproto.String("google.rpc"),
			},
			{
				Name:    googleproto.String("google/type/money.proto"),
				Package: googleproto.String("google.type"),
			},
			{
				Name:    googleproto.String("buf/validate/validate.proto"),
				Package: googleproto.String("buf.validate"),
			},
			{
				Name:    googleproto.String("buf/validate/priv/private.proto"),
				Package: googleproto.String("buf.validate.priv"),
			},
			{
				Name:    googleproto.String("saas/accounts/v1/accounts.proto"),
				Package: googleproto.String("saas.accounts.v1"),
				Dependency: []string{
					"google/protobuf/timestamp.proto",
					"google/api/annotations.proto",
					"buf/validate/validate.proto",
				},
			},
			{
				Name:    googleproto.String("google/protobuf/accounts_extras.proto"),
				Package: googleproto.String("saas.accounts.v1"),
			},
		},
	}

	image, _ := markSet(t, set, languages.GO)

	want := map[string]string{
		"google/protobuf/timestamp.proto":       "",
		"google/protobuf/compiler/plugin.proto": "",
		"google/api/annotations.proto":          "buf.build/googleapis/googleapis",
		"google/rpc/status.proto":               "buf.build/googleapis/googleapis",
		"google/type/money.proto":               "buf.build/googleapis/googleapis",
		"buf/validate/validate.proto":           "buf.build/bufbuild/protovalidate",
		"buf/validate/priv/private.proto":       "buf.build/bufbuild/protovalidate",
		"saas/accounts/v1/accounts.proto":       "-",
		"google/protobuf/accounts_extras.proto": "-",
	}
	if len(image.GetFile()) != len(want) {
		t.Fatalf("marked image has %d files, want %d", len(image.GetFile()), len(want))
	}
	for _, file := range image.GetFile() {
		expected, known := want[file.GetName()]
		if !known {
			t.Fatalf("unexpected file %s in marked image", file.GetName())
		}
		isImport, moduleIdentity := bufImageExtension(t, file)
		if isImport != (expected != "-") {
			t.Errorf("%s: is_import = %v, want %v", file.GetName(), isImport, expected != "-")
		}
		if expected != "-" && moduleIdentity != expected {
			t.Errorf("%s: module identity = %q, want %q", file.GetName(), moduleIdentity, expected)
		}
	}

	own := image.GetFile()[7]
	if len(own.GetDependency()) != 3 {
		t.Errorf("module file lost its dependencies: %v", own.GetDependency())
	}
}

// TestMarkUpstreamModulesAsImportsSkipsTypeScript pins the language gate, and
// pins that it is TypeScript-shaped, not Go-shaped.
//
// Go and Python both resolve a dropped file upstream: Go through the
// go_package managed mode leaves pointing at the canonical package, Python
// through an absolute `from buf.validate import ...` that only gets rewritten
// under the library's own package when the tree actually contains that root.
// Leaving Python vendoring its own copy is not a safe default — a consumer
// that also installs protovalidate hits the same duplicate registration the Go
// client used to, as `duplicate file name buf/validate/validate.proto` out of
// the descriptor pool.
//
// TypeScript genuinely cannot: protobuf-es emits a relative import of the
// dependency's own generated file, which no npm package can satisfy, so
// dropping the file would leave the bindings importing something buf never
// wrote. The well-known types are dropped for every language: every runtime
// ships them.
func TestMarkUpstreamModulesAsImportsSkipsTypeScript(t *testing.T) {
	set := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    googleproto.String("google/protobuf/timestamp.proto"),
				Package: googleproto.String("google.protobuf"),
			},
			{
				Name:    googleproto.String("buf/validate/validate.proto"),
				Package: googleproto.String("buf.validate"),
			},
			{
				Name:    googleproto.String("google/api/annotations.proto"),
				Package: googleproto.String("google.api"),
			},
		},
	}

	for lang, mapsShared := range map[languages.Language]bool{
		languages.GO:         true,
		languages.PYTHON:     true,
		languages.TYPESCRIPT: false,
	} {
		image, _ := markSet(t, set, lang)
		want := map[string]bool{
			"google/protobuf/timestamp.proto": true,
			"buf/validate/validate.proto":     mapsShared,
			"google/api/annotations.proto":    mapsShared,
		}
		for _, file := range image.GetFile() {
			isImport, _ := bufImageExtension(t, file)
			if isImport != want[file.GetName()] {
				t.Errorf("%s: %s is_import = %v, want %v", lang, file.GetName(), isImport, want[file.GetName()])
			}
		}
	}
}

// TestMarkUpstreamModulesAsImportsReportsPythonPackages pins the dependency
// hand-off: a Python library that stops carrying its own copy of a shared
// module has to declare the distribution that supplies it instead, so the
// marking step is what names those distributions.
func TestMarkUpstreamModulesAsImportsReportsPythonPackages(t *testing.T) {
	set := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    googleproto.String("google/protobuf/timestamp.proto"),
				Package: googleproto.String("google.protobuf"),
			},
			{
				Name:    googleproto.String("google/api/annotations.proto"),
				Package: googleproto.String("google.api"),
			},
			{
				Name:    googleproto.String("google/rpc/status.proto"),
				Package: googleproto.String("google.rpc"),
			},
			{
				Name:    googleproto.String("buf/validate/validate.proto"),
				Package: googleproto.String("buf.validate"),
			},
		},
	}

	_, marked := markSet(t, set, languages.PYTHON)
	got := pythonPackagesFor(marked)
	want := []string{"googleapis-common-protos"}
	if !slices.Equal(got, want) {
		t.Fatalf("pythonPackagesFor = %v, want %v", got, want)
	}

	// The well-known types come from protobuf, which the scaffold already
	// depends on, so a contract importing only those adds nothing.
	_, wktOnly := markSet(t, &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{{
			Name:    googleproto.String("google/protobuf/timestamp.proto"),
			Package: googleproto.String("google.protobuf"),
		}},
	}, languages.PYTHON)
	if got := pythonPackagesFor(wktOnly); len(got) != 0 {
		t.Fatalf("pythonPackagesFor(well-known types only) = %v, want none", got)
	}
}

// TestUpstreamModulesInReportsWhatMarkingWould pins the sources path against
// the descriptor-set path: a library generated from proto sources leaves the
// same shared modules to their distributions, so it must declare the same
// packages, and its own first-party files declare none.
func TestUpstreamModulesInReportsWhatMarkingWould(t *testing.T) {
	set := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{Name: googleproto.String("google/protobuf/timestamp.proto"), Package: googleproto.String("google.protobuf")},
			{Name: googleproto.String("google/api/annotations.proto"), Package: googleproto.String("google.api")},
			{Name: googleproto.String("google/api/http.proto"), Package: googleproto.String("google.api")},
			{Name: googleproto.String("buf/validate/validate.proto"), Package: googleproto.String("buf.validate")},
			{Name: googleproto.String("authority/v1/authority.proto"), Package: googleproto.String("authority.v1")},
		},
	}

	_, marked := markSet(t, set, languages.PYTHON)
	fromSources := upstreamModulesIn(set, languages.PYTHON)
	if got, want := pythonPackagesFor(fromSources), pythonPackagesFor(marked); !slices.Equal(got, want) {
		t.Fatalf("sources path declares %v, descriptor-set path %v", got, want)
	}
	if got := pythonPackagesFor(fromSources); !slices.Equal(got, []string{"googleapis-common-protos"}) {
		t.Fatalf("pythonPackagesFor(upstreamModulesIn) = %v", got)
	}

	ownOnly := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
		{Name: googleproto.String("authority/v1/authority.proto"), Package: googleproto.String("authority.v1")},
	}}
	if got := upstreamModulesIn(ownOnly, languages.PYTHON); len(got) != 0 {
		t.Fatalf("upstreamModulesIn(first-party only) = %v, want none", got)
	}
}

// TestMarkUpstreamModulesAsImportsWireFormat pins the exact bytes buf reads
// the markers from. Every other assertion in this file is written against the
// same field-number constants the markers are built from, so it would keep
// passing if those drifted from buf.alpha.image.v1's actual schema and buf
// silently went back to generating — and go_package-rewriting — these files;
// this is what catches that.
func TestMarkUpstreamModulesAsImportsWireFormat(t *testing.T) {
	set := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			{
				Name:    googleproto.String("google/protobuf/timestamp.proto"),
				Package: googleproto.String("google.protobuf"),
			},
			{
				Name:    googleproto.String("buf/validate/validate.proto"),
				Package: googleproto.String("buf.validate"),
			},
		},
	}

	image, _ := markSet(t, set, languages.GO)

	// Field 8042, length-delimited (0xd2 0xf6 0x03), wrapping is_import=true
	// (0x08 0x01).
	wellKnown := []byte{0xd2, 0xf6, 0x03, 0x02, 0x08, 0x01}
	if got := []byte(image.GetFile()[0].ProtoReflect().GetUnknown()); !bytes.Equal(got, wellKnown) {
		t.Fatalf("well-known type extension = % x, want % x", got, wellKnown)
	}

	// The same, plus module_info (field 2) wrapping name (field 1) wrapping
	// remote/owner/repository (fields 1, 2, 3).
	var moduleName []byte
	moduleName = append(moduleName, 0x0a, 0x09)
	moduleName = append(moduleName, "buf.build"...)
	moduleName = append(moduleName, 0x12, 0x08)
	moduleName = append(moduleName, "bufbuild"...)
	moduleName = append(moduleName, 0x1a, 0x0d)
	moduleName = append(moduleName, "protovalidate"...)
	moduleInfo := append([]byte{0x0a, byte(len(moduleName))}, moduleName...)
	extension := append([]byte{0x08, 0x01, 0x12, byte(len(moduleInfo))}, moduleInfo...)
	mapped := append([]byte{0xd2, 0xf6, 0x03, byte(len(extension))}, extension...)
	if got := []byte(image.GetFile()[1].ProtoReflect().GetUnknown()); !bytes.Equal(got, mapped) {
		t.Fatalf("protovalidate extension = % x, want % x", got, mapped)
	}
}

func markSet(t *testing.T, set *descriptorpb.FileDescriptorSet, lang languages.Language) (*descriptorpb.FileDescriptorSet, []upstreamProtoModule) {
	t.Helper()
	before, err := googleproto.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	data, marked, err := markUpstreamModulesAsImports(set, lang)
	if err != nil {
		t.Fatalf("markUpstreamModulesAsImports(%s): %v", lang, err)
	}
	// The caller keeps reading the parsed contract after marking it (see
	// targetFilesForEndpoint), so the marking must not reach back into it.
	after, err := googleproto.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("markUpstreamModulesAsImports(%s) mutated its argument", lang)
	}
	var image descriptorpb.FileDescriptorSet
	if err := googleproto.Unmarshal(data, &image); err != nil {
		t.Fatalf("unmarshal marked image: %v", err)
	}
	return &image, marked
}

// bufImageExtension reads back the
// buf.alpha.image.v1.ImageFileExtension buf keeps on a FileDescriptorProto's
// extension field 8042: is_import, which tells buf the file is in the image
// only to resolve imports, and the "remote/owner/repository" identity of the
// buf module it came from, which managed mode's except list matches against.
func bufImageExtension(t *testing.T, file *descriptorpb.FileDescriptorProto) (bool, string) {
	t.Helper()
	extension := bufImageExtensionBytes(t, file)
	var isImport bool
	var moduleIdentity string
	for len(extension) > 0 {
		number, kind, headerLength := protowire.ConsumeTag(extension)
		if headerLength < 0 {
			t.Fatalf("%s: cannot read image file extension tag: %v", file.GetName(), protowire.ParseError(headerLength))
		}
		extension = extension[headerLength:]
		switch {
		case number == bufImageFileIsImportField && kind == protowire.VarintType:
			value, length := protowire.ConsumeVarint(extension)
			if length < 0 {
				t.Fatalf("%s: cannot read is_import: %v", file.GetName(), protowire.ParseError(length))
			}
			isImport = value == 1
			extension = extension[length:]
		case number == bufImageFileModuleInfoField && kind == protowire.BytesType:
			value, length := protowire.ConsumeBytes(extension)
			if length < 0 {
				t.Fatalf("%s: cannot read module_info: %v", file.GetName(), protowire.ParseError(length))
			}
			moduleIdentity = bufModuleIdentity(t, file.GetName(), value)
			extension = extension[length:]
		default:
			skipped := protowire.ConsumeFieldValue(number, kind, extension)
			if skipped < 0 {
				t.Fatalf("%s: cannot skip image file extension field %d: %v", file.GetName(), number, protowire.ParseError(skipped))
			}
			extension = extension[skipped:]
		}
	}
	return isImport, moduleIdentity
}

// bufImageExtensionBytes returns the raw ImageFileExtension bytes carried on
// file, or nil when it carries none.
func bufImageExtensionBytes(t *testing.T, file *descriptorpb.FileDescriptorProto) []byte {
	t.Helper()
	unknown := []byte(file.ProtoReflect().GetUnknown())
	for len(unknown) > 0 {
		number, kind, headerLength := protowire.ConsumeTag(unknown)
		if headerLength < 0 {
			t.Fatalf("%s: cannot read unknown field tag: %v", file.GetName(), protowire.ParseError(headerLength))
		}
		unknown = unknown[headerLength:]
		if number != bufImageFileExtensionField || kind != protowire.BytesType {
			skipped := protowire.ConsumeFieldValue(number, kind, unknown)
			if skipped < 0 {
				t.Fatalf("%s: cannot skip unknown field %d: %v", file.GetName(), number, protowire.ParseError(skipped))
			}
			unknown = unknown[skipped:]
			continue
		}
		extension, valueLength := protowire.ConsumeBytes(unknown)
		if valueLength < 0 {
			t.Fatalf("%s: cannot read image file extension: %v", file.GetName(), protowire.ParseError(valueLength))
		}
		return extension
	}
	return nil
}

// bufModuleIdentity renders a buf.alpha.image.v1.ModuleInfo's name as buf
// writes it in managed mode's except list: "remote/owner/repository".
func bufModuleIdentity(t *testing.T, fileName string, moduleInfo []byte) string {
	t.Helper()
	number, kind, headerLength := protowire.ConsumeTag(moduleInfo)
	if headerLength < 0 || number != bufModuleInfoNameField || kind != protowire.BytesType {
		t.Fatalf("%s: module_info does not start with a name field: % x", fileName, moduleInfo)
	}
	name, valueLength := protowire.ConsumeBytes(moduleInfo[headerLength:])
	if valueLength < 0 {
		t.Fatalf("%s: cannot read module name: %v", fileName, protowire.ParseError(valueLength))
	}
	segments := map[protowire.Number]string{}
	for len(name) > 0 {
		fieldNumber, fieldKind, tagLength := protowire.ConsumeTag(name)
		if tagLength < 0 || fieldKind != protowire.BytesType {
			t.Fatalf("%s: cannot read module name field: % x", fileName, name)
		}
		value, length := protowire.ConsumeString(name[tagLength:])
		if length < 0 {
			t.Fatalf("%s: cannot read module name field %d: %v", fileName, fieldNumber, protowire.ParseError(length))
		}
		segments[fieldNumber] = value
		name = name[tagLength+length:]
	}
	return segments[bufModuleNameRemoteField] + "/" + segments[bufModuleNameOwnerField] + "/" + segments[bufModuleNameRepositoryField]
}

// A service that vendors an upstream module's protos under its own tree does
// not have them generated as its own files.
func TestVendoredUpstreamProtosAreNotOwnSources(t *testing.T) {
	set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
		{Name: googleproto.String("documents/v1/api.proto"), Package: googleproto.String("documents.v1")},
		{Name: googleproto.String("codefly/base/v1/agent.proto"), Package: googleproto.String("codefly.base.v1")},
	}}
	own := []coreproto.Source{{Path: "documents/v1/api.proto"}}
	if vendorsUpstreamModules(own, set, languages.GO, linkedGoBindings()...) {
		t.Fatal("a service's own file is not an upstream module")
	}
	vendored := append(own, coreproto.Source{Path: "codefly/base/v1/agent.proto"})
	if !vendorsUpstreamModules(vendored, set, languages.GO, linkedGoBindings()...) {
		t.Fatal("a vendored codefly/base file is an upstream module's")
	}
}

// The hop's policy option is foreign to a Go library by its go_package, the
// package whose bindings the CLI links: vendored under a module's tree it is
// the hop's file, while a module's own file under the same path is its own.
func TestTheVendoredHopOptionIsForeignByItsGoPackage(t *testing.T) {
	policy := hopv1.File_authority_hop_v1_policy_proto
	goPackage := policy.Options().(*descriptorpb.FileOptions).GetGoPackage()
	set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{
		{Name: googleproto.String("documents/v1/api.proto"), Package: googleproto.String("documents.v1")},
		{Name: googleproto.String(policy.Path()), Package: googleproto.String(string(policy.Package())),
			Options: &descriptorpb.FileOptions{GoPackage: googleproto.String(goPackage)}},
		{Name: googleproto.String("authority/hop/v1/notes.proto"), Package: googleproto.String("authority.hop.v1"),
			Options: &descriptorpb.FileOptions{GoPackage: googleproto.String("github.com/acme/documents/pkg/gen/authority/hop/v1;hopv1")}},
	}}
	own := []coreproto.Source{{Path: "documents/v1/api.proto"}, {Path: "authority/hop/v1/notes.proto"}}
	if vendorsUpstreamModules(own, set, languages.GO, linkedGoBindings()...) {
		t.Fatal("a module's own file under the hop's path is its own")
	}
	if !vendorsUpstreamModules(append(own, coreproto.Source{Path: policy.Path()}), set, languages.GO, linkedGoBindings()...) {
		t.Fatal("the vendored hop option is the hop module's, imported by its go_package")
	}
	if vendorsUpstreamModules(append(own, coreproto.Source{Path: policy.Path()}), set, languages.PYTHON) {
		t.Fatal("no Python distribution publishes the hop option, so a Python library owns it")
	}
	importPath, _, _ := strings.Cut(goPackage, ";")
	if got := linkedGoBindings(); importPath == "" || !slices.Equal(got, []string{importPath}) {
		t.Fatalf("linked Go bindings %v do not name the hop's go_package %q", got, goPackage)
	}
}

func TestClientLibraryImportsBindingsFromItsRequiredModule(t *testing.T) {
	dir := t.TempDir()
	const module = "example.com/facade/api"
	const filename = "facade.proto"
	sources := []coreproto.Source{{Path: filename}}
	set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{Name: googleproto.String(filename), Options: &descriptorpb.FileOptions{GoPackage: googleproto.String(module + "/gen;facade")}}}}
	requires, err := libraryGoRequirements(dir)
	if err != nil || vendorsUpstreamModules(sources, set, languages.GO, requires...) {
		t.Fatalf("new library owns facade.proto: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/chat/client\n\ngo 1.26\n\nrequire "+module+" v1.0.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	requires, err = libraryGoRequirements(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !vendorsUpstreamModules(sources, set, languages.GO, requires...) {
		t.Fatal("declared owner of facade.proto was ignored")
	}
	if vendorsUpstreamModules(sources, set, languages.TYPESCRIPT, requires...) {
		t.Fatal("Go ownership affected TypeScript")
	}
}

func TestPythonFacadeTargetsFromMultiPackageEndpoint(t *testing.T) {
	endpoint := composition.APIContractEndpoint{Services: []composition.APIContractService{
		{Name: "Admin", FullName: "host.v1.Admin"},
		{Name: "Lookup", FullName: "directory.v1.Lookup"},
		{Name: "Shared", FullName: "interfaces.v1.Shared", Interface: "sample/shared@1"},
	}}
	admin := protoFile("admin.proto", []string{"types.proto"}, nil, nil,
		service("Admin", method("Visit", ".types.v1.Data", ".types.v1.Data")))
	admin.Package = googleproto.String("host.v1")
	data := protoFile("types.proto", nil, []*descriptorpb.DescriptorProto{message("Data")}, nil)
	data.Package = googleproto.String("types.v1")
	lookup := protoFile("lookup.proto", nil, nil, nil, service("Lookup"))
	lookup.Package = googleproto.String("directory.v1")
	shared := protoFile("interface.proto", nil, nil, nil, service("Shared"))
	shared.Package = googleproto.String("interfaces.v1")
	unused := protoFile("unused.proto", nil, nil, nil)
	set := descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{admin, data, lookup, shared, unused}}
	entry := ContractEntry{Endpoint: endpoint}
	for _, f := range set.File {
		entry.PythonTargetSources = append(entry.PythonTargetSources, coreproto.Source{Path: f.GetName()})
	}
	got, err := targetFilesForEndpoint(&set, &entry)
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"admin.proto", "lookup.proto", "types.proto"}; !slices.Equal(got, want) {
		t.Fatalf("facade targets = %v, want %v", got, want)
	}
}
