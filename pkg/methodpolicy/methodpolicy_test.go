package methodpolicy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/composition"
)

func TestATemplateIsSpelledOneVariablePerSegment(t *testing.T) {
	for template, want := range map[string]string{
		"/v1/x/{name}":          "/v1/x/{name}",
		"/v1/x/{name=*}":        "/v1/x/{name}",
		"/v1/x/{name=**}":       "/v1/x/{name=**}",
		"/v1/x/{name=a/*}:verb": "/v1/x/a/{name}:verb",
		"/v1/x/{name=a/*/b/**}": "/v1/x/a/{name}/b/{name=**}",
		"/v1/{a}/{b=*}/{c=d/*}": "/v1/{a}/{b}/d/{c}",
		"/v1/x/{broken":         "/v1/x/{broken",
	} {
		if got := plainTemplate(template); got != want {
			t.Errorf("%s: %s, want %s", template, got, want)
		}
	}
}

func TestMultiPackagePoliciesRequireCatalog(t *testing.T) {
	_, err := endpointServes(nil, "accounts", &composition.ProvidedAPIContract{Endpoint: "connect"})
	if err == nil || !strings.Contains(err.Error(), "endpoint accounts/connect has no single protobuf package") || !strings.Contains(err.Error(), composition.APIContractCatalogFileName) {
		t.Fatalf("missing listener inventory: %v", err)
	}
}

func TestEmptyCatalogRequiresEmptySource(t *testing.T) {
	dir := t.TempDir()
	contract := &composition.ProvidedAPIContract{Endpoint: "http", Kind: composition.APIContractKindOpenAPI, Path: "api.json"}
	for _, fields := range []string{`"paths":{}`, `"paths":null`, `"paths":{},"Paths":{"/other":{"get":{}}}`, `"paths":{"/other":{"get":{}}}`} {
		data := []byte(`{"swagger":"2.0","info":{"title":"API","version":"1"},` + fields + `}`)
		if err := os.WriteFile(filepath.Join(dir, contract.Path), data, 0600); err != nil {
			t.Fatal(err)
		}
		contract.Digest = composition.APIContractDigest(data)
		catalog := &composition.APIContractCatalog{Endpoints: []composition.APIContractEndpoint{{
			Service: "backend", Endpoint: contract.Endpoint, Kind: contract.Kind, Digest: contract.Digest, Routes: []composition.APIContractRoute{},
		}}}
		methods, _, err := Contract(dir, catalog, "backend", contract)
		if (err == nil) != (fields == `"paths":{}`) || len(methods) != 0 {
			t.Fatalf("fields %s: methods %v, err %v", fields, methods, err)
		}
	}
}
