package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	compositionv1 "github.com/codefly-dev/authority/libraries/authority-client/go/gen/host/composition/v1"
	solutionhost "github.com/codefly-dev/authority/libraries/solutionhost/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Use fixed canonical bytes. Rebuilding the payload with the reader's
// manifest type could silently drop the very fields being qualified.
func TestPairedRunnerPreservesSolutionApps(t *testing.T) {
	const alias = `{"alias":"shop",`
	const apps = `"apps":[{"actions":[{"call":{"audience":"billing","binding":"invoices","input":"empty","procedure":"/billing.v1.Invoices/ListInvoices","scopes":["billing.invoice:read"]},"label":"Invoices","operation":"invoice.list"}],"name":"chat","solution":"shop","title":"Chat"}],`
	const authority = `"authority":{"bindings":[{"audience":"billing","id":"invoices","operations":{"invoke":["billing.invoice:read"]}}],"principal":"shop"},`
	const identity = `"binding":"acme.local.shop","generation":3,"host":{"coordinate":"acme/local/dev","domain":"acme"},"kind":"solution","release":{"name":"shop","publisher":"acme","version":"1.0.0"},"schema":"codefly/module-manifest/v1",`
	const counts = `"source_stats":{"languages":[{"generated":9,"handwritten":123,"language":"go","tests":15}],"schema":"codefly/source-stats/v1"},`
	const workloads = `"workloads":[{"container":"backend","service":"backend"}]}`
	for _, tc := range []struct {
		name, selection, stats, refusal string
	}{
		{"legacy", "", "", ""},
		{"app only", apps, "", ""},
		{"app with counts", apps, counts, ""},
		{"non-string label", strings.Replace(apps, `"label":"Invoices"`, `"label":true`, 1), "", "expected strings"},
		{"unknown action field", strings.Replace(apps, `"label"`, `"extra":"value","label"`, 1), "", "extra"},
		{"scope outside binding", strings.Replace(apps, "billing.invoice:read", "billing.other:read", 1), "", "lacks invoke scope"},
		{"noncanonical", strings.Replace(apps, `"name":`, `"name": `, 1), "", "canonical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(alias + tc.selection + authority + identity + tc.stats + workloads)
			envelope, err := solutionhost.SignEnvelope(payload, nativeSigner(t))
			require.NoError(t, err)
			carrier := &compositionv1.SignedManifestV1{Document: payload, Envelope: envelope}
			data, err := protojson.Marshal(&compositionv1.ApplyManifestRequest{Carrier: carrier})
			require.NoError(t, err)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "shop.json"), data, 0o600))
			host := &applyHost{}
			reads := 0
			sender := &PairedApply{
				Client: applyHostClient(t, host),
				Credential: func() (string, error) {
					reads++
					return "test", nil
				},
				Sleep: noPause,
			}
			receipts, err := sender.Apply(t.Context(), dir)
			if err != nil {
				require.Zero(t, reads)
				require.Empty(t, host.seen)
			}
			if tc.refusal != "" {
				require.ErrorContains(t, err, tc.refusal)
				return
			}
			require.NoError(t, err)
			require.Len(t, receipts, 1)
			require.True(t, receipts[0].Accepted)
			require.Equal(t, 1, reads)
			require.Len(t, host.seen, 1)
			require.True(t, proto.Equal(carrier, host.seen[0].GetCarrier()))
		})
	}
}
