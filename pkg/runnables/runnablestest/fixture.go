// Package runnablestest lays out the tree `codefly generate runnables` writes,
// for the surfaces that read it. Generation is tested against real descriptors
// in cmd/generate; list, show and the MCP tool are tested against this, so
// they exercise the same on-disk shape without each rebuilding a descriptor
// set to get at it.
package runnablestest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/cli/pkg/runnables"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runnablev1 "github.com/codefly-dev/core/generated/go/codefly/runnable/v1"
	"github.com/codefly-dev/core/resources"
	corerunnable "github.com/codefly-dev/core/runnable"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Method is the method the fixture's operation adapts.
const Method = "/documents.ingest.v1.IngestionService/ApplyText"

const documentKind = "documents"

// Package builds the package one derived operation carries: a SERVICE package
// whose implementation is a method an owner service already publishes.
func Package(t *testing.T, workspace, module, name string) *basev1.RunnablePackage {
	t.Helper()
	pkg, err := corerunnable.PreparePackage(&basev1.RunnablePackage{
		Schema:   corerunnable.PackageSchemaV1,
		Identity: &basev1.RunnableIdentity{Workspace: workspace, Module: module, Name: name, Version: "0.1.0"},
		Agent:    &basev1.Agent{Kind: basev1.Agent_SERVICE, Name: "go", Version: "0.0.48", Publisher: "codefly.dev"},
		Contract: &basev1.RunnableContract{
			Protocol: resources.RunnableServiceProtocolV1,
			Input:    &basev1.RunnableSchema{Fields: []*basev1.RunnableField{{Name: "text", Type: basev1.RunnableField_STRING}}},
			Output:   &basev1.RunnableSchema{Fields: []*basev1.RunnableField{{Name: "minted", Type: basev1.RunnableField_BOOLEAN}}},
		},
		Execution: &basev1.RunnableExecution{
			Facilities:     []*basev1.RunnableFacility{{Kind: basev1.RunnableFacility_SERVICE}},
			Timeout:        durationpb.New(time.Minute),
			Cancellation:   basev1.RunnableExecution_CANCELLATION_NONE,
			Recovery:       basev1.RunnableExecution_RECOVERY_RECEIPT,
			Completion:     basev1.RunnableExecution_COMPLETION_CALL,
			MaxInputBytes:  resources.DefaultRunnablePayloadBytes,
			MaxOutputBytes: resources.DefaultRunnablePayloadBytes,
		},
		ServiceOperations: []*basev1.RunnableServiceOperation{{
			Module: module, Name: "runtime-worker", Endpoint: "grpc",
			Operation:     Method,
			InputMessage:  "documents.ingest.v1.ApplyTextRequest",
			OutputMessage: "documents.ingest.v1.ApplyTextResponse",
			Adaptation:    basev1.RunnableServiceOperation_ADAPTATION_BOUNDED_JSON_V1,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return pkg
}

// Write lays out one derived operation under moduleDir and returns its
// package, so a caller can assert against the digest it was written with.
func Write(t *testing.T, moduleDir, workspace, module, name string) *basev1.RunnablePackage {
	t.Helper()
	pkg := Package(t, workspace, module, name)
	op := pkg.GetServiceOperations()[0]
	relative := filepath.Join("contracts", "runnables", op.GetName(), op.GetEndpoint(), "ApplyText")

	packageBytes, err := runnables.CanonicalJSON(pkg)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(moduleDir, relative, runnables.PackageFileName), packageBytes)
	write(t, filepath.Join(moduleDir, relative, runnables.OperationFileName), marshal(t, &runnables.Operation{
		Method:         Method,
		AttemptTimeout: "10s",
		TotalTimeout:   "1m0s",
		MaxAttempts:    1,
		Backoff:        "1s",
		RetryableCodes: []string{"UNAVAILABLE"},
		Audience:       "documents.ingestion",
		InvokeScopes:   []runnables.Scope{{ResourceKind: documentKind, Actions: []string{"ingest", "read"}}},
		LookupScopes:   []runnables.Scope{{ResourceKind: documentKind, Actions: []string{"read"}}},
		LookupMethod:   "/documents.ingest.v1.IngestionService/LookupText",
		Completion:     basev1.RunnableExecution_COMPLETION_CALL.String(),
	}))
	write(t, filepath.Join(moduleDir, "contracts", "runnables", runnables.IndexFileName), marshal(t, &runnables.Index{
		Schema:    runnables.IndexSchema,
		Workspace: workspace,
		Module:    module,
		Operations: []runnables.IndexEntry{{
			Name:          name,
			Version:       "0.1.0",
			Digest:        pkg.GetDigest(),
			Service:       op.GetName(),
			Endpoint:      op.GetEndpoint(),
			Method:        op.GetOperation(),
			InputMessage:  op.GetInputMessage(),
			OutputMessage: op.GetOutputMessage(),
			Path:          filepath.ToSlash(relative),
		}},
	}))
	return pkg
}

func marshal(t *testing.T, document any) []byte {
	t.Helper()
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Prepared returns a published binding with a real contract and optional endpoint reference.
func Prepared(t *testing.T, name, address string) string {
	t.Helper()
	const base = "https://owner.invalid"
	pkg := Package(t, "demo", "documents", "apply")
	op := pkg.GetServiceOperations()[0]
	binding := &runnablev1.PreparedBinding{
		ToolPublished: true,
		Operation:     &runnablev1.PreparedOperation{Module: op.GetModule(), Service: op.GetName(), Endpoint: op.GetEndpoint(), Spelling: op.GetOperation()},
		Call:          &runnablev1.PreparedCall{Address: base, Route: &runnablev1.PreparedCall_Connect{Connect: &runnablev1.ConnectProcedure{Procedure: Method}}},
		Contract:      pkg.GetContract(),
		Policy: &runnablev1.Operation{
			AttemptTimeout: durationpb.New(time.Second),
			TotalTimeout:   durationpb.New(time.Minute),
			MaxAttempts:    1,
			Backoff:        durationpb.New(time.Second),
			Completion:     basev1.RunnableExecution_COMPLETION_CALL,
			Audience:       "documents.ingestion",
			InvokeScopes:   []*basev1.WorkScopeV1{{ResourceKind: documentKind, Actions: []string{"write"}, ResourceIds: []string{"doc-1"}}},
			Tool:           &runnablev1.ToolExposure{Name: name, Description: "Apply text.", Effect: runnablev1.ToolExposure_EFFECT_MUTATION},
		},
	}
	raw, err := corerunnable.EncodePrepared(binding)
	if err != nil {
		t.Fatal(err)
	}
	if address == "" {
		return string(raw)
	}
	return strings.Replace(string(raw), base, address, 1)
}
