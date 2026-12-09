package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/cli/pkg/composition"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

// The shape that prompted the check: a platform workspace that pins saas at a
// release behind the newest and authority at a commit behind main, holding
// both on purpose, and a product that imports that workspace at a commit and
// states none of its modules.
const (
	platformModules = "name: platform-core\nlayout: modules\nmodule-resolution:\n    saas: git\n    authority: git\n    model: git\nmodules:\n" +
		"    - name: saas\n      source: owner/saas\n      version: \"0.0.121\"\n" +
		"    - name: authority\n      source: owner/test\n      version: \"%s\"\n" +
		"    - name: model\n      source: owner/model\n      version: \"0.1.14\"\n"
	platformHolds = "pin-holds:\n" +
		"    - name: saas\n      pin: \"0.0.121\"\n      reason: 0.2.0 is published only as a module package\n      until: %s\n" +
		"    - name: authority\n      pin: %s\n      reason: qualified at this commit while main takes large changes\n      until: %s\n"
	productManifest = "name: product\nlayout: modules\nworkspaces:\n" +
		"    - name: platform-core\n      source: owner/test\n      version: \"%s\"\n" +
		"solutions:\n    - name: wiki\n      source: owner/wiki\n      version: \"1.0.0\"\n%s"
)

// importedPlatform publishes one revision of the platform workspace per
// manifest in a local repository that stands for owner/test, and stubs every
// other source. It returns the pinned authority commit and the revisions, the
// last of which is the tip of main. No network, no credentials.
func importedPlatform(t *testing.T, manifests ...func(authority string) string) (authority string, revisions []string) {
	t.Helper()
	t.Setenv("CODEFLY_HOME", t.TempDir())
	t.Setenv(composition.ModuleCacheEnv, t.TempDir())
	source, commits := currencySource(t)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+source+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/owner/test.git")
	repo := strings.TrimPrefix(source, "file://")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	authority = commits[1]
	for _, manifest := range manifests {
		require.NoError(t, os.WriteFile(filepath.Join(repo, resources.WorkspaceConfigurationName), []byte(manifest(authority)), 0o644))
		git("add", resources.WorkspaceConfigurationName)
		git("commit", "-qm", "platform")
		revisions = append(revisions, git("rev-parse", "HEAD"))
	}
	tip := revisions[len(revisions)-1]
	heads := map[string]*composition.SourceHead{
		"owner/test":  {Branch: "main", Tip: tip, Tags: []string{"v1.0.0", "v1.1.0"}},
		"owner/saas":  {Branch: "main", Tip: strings.Repeat("a", 40), Tags: []string{"v0.0.121", "v0.2.0"}},
		"owner/model": {Branch: "main", Tip: strings.Repeat("b", 40), Tags: []string{"v0.1.14"}},
		"owner/wiki":  {Branch: "main", Tip: strings.Repeat("c", 40), Tags: []string{"v1.0.0"}},
	}
	previous := readSourceHead
	readSourceHead = func(_ context.Context, source string) (*composition.SourceHead, error) {
		if head := heads[source]; head != nil {
			return head, nil
		}
		return nil, fmt.Errorf("no such source %s", source)
	}
	t.Cleanup(func() { readSourceHead = previous })
	return authority, revisions
}

func heldPlatform(saasUntil, authorityUntil string) func(string) string {
	return func(authority string) string {
		return fmt.Sprintf(platformModules, authority) + fmt.Sprintf(platformHolds, saasUntil, authority, authorityUntil)
	}
}

func unheldPlatform(authority string) string { return fmt.Sprintf(platformModules, authority) }

func strictPins(t *testing.T, dir string) *workspaceReadinessReport {
	t.Helper()
	return workspaceReadiness(composition.WithWorkspaceResolver(t.Context()),
		&workspaceReadinessOptions{dir: dir, env: "local", timeout: 30 * time.Second, requireCurrentPins: true})
}

func product(t *testing.T, platformRevision, extra string) string {
	t.Helper()
	return writeTestWorkspace(t, map[string]string{resources.WorkspaceConfigurationName: fmt.Sprintf(productManifest, platformRevision, extra)})
}

func pinSummary(t *testing.T, report *workspaceReadinessReport) string {
	t.Helper()
	for _, check := range report.Checks {
		if check.Name == "pin currency" && check.Status == "ok" {
			return check.Message
		}
	}
	t.Fatalf("the pin comparison did not run: %s", reportJSON(t, report))
	return ""
}

// The platform holds two of its own pins; the product that imports it states
// neither module and must reach the platform's verdict on them, saying whose
// hold it is.
func TestAProductInheritsTheHoldsOfThePlatformItImports(t *testing.T) {
	_, revisions := importedPlatform(t, heldPlatform("2999-12-22", "2999-12-15"))

	report := strictPins(t, product(t, revisions[0], ""))
	require.Empty(t, failedPinChecks(report), reportJSON(t, report))
	require.Equal(t, "5 pins compared with their sources: 3 current, 0 stale, 2 held (2 by an imported workspace)", pinSummary(t, report))
	require.Equal(t, "2999-12-15", report.heldUntil, "a render's judgement stands only as long as the earliest inherited hold")

	saas := findCheck(report, "pin currency of saas")
	require.NotNil(t, saas)
	require.Equal(t, codePinHeld, saas.Code)
	require.Equal(t, checkStatusWarn, saas.Status)
	require.Equal(t, "platform-core", saas.InheritedFrom)
	require.Equal(t, "saas (declared by workspace platform-core) pins owner/saas at tag 0.0.121: 1 release behind the newest, 0.2.0"+
		" -- HELD until 2999-12-22 by imported workspace platform-core (inherited from its pin-holds): 0.2.0 is published only as a module package", saas.Message)
	require.Contains(t, saas.Remediation, "workspace platform-core drops the hold")

	authority := findCheck(report, "pin currency of authority")
	require.NotNil(t, authority)
	require.Equal(t, codePinHeld, authority.Code)
	require.Equal(t, "platform-core", authority.InheritedFrom)
	require.Contains(t, authority.Message, "behind main")
	require.Contains(t, authority.Message, "HELD until 2999-12-15 by imported workspace platform-core")

	var decoded struct {
		Checks []map[string]any `json:"checks"`
	}
	require.NoError(t, json.Unmarshal([]byte(reportJSON(t, report)), &decoded))
	inherited := 0
	for _, check := range decoded.Checks {
		if from, ok := check["inherited_from"]; ok {
			require.Equal(t, "platform-core", from)
			require.Equal(t, codePinHeld, check["code"])
			inherited++
		}
	}
	require.Equal(t, 2, inherited, "--json names the workspace on the two held pins and on nothing else")

	// The platform's own verdict on the same pins is what it was: its holds
	// are its own, and nothing in its report says otherwise.
	ws, err := resources.LoadWorkspaceFromDir(composition.WithWorkspaceResolver(t.Context()), product(t, revisions[0], ""))
	require.NoError(t, err)
	own := strictPins(t, ws.ComposedWorkspaces()[0].Dir())
	require.Empty(t, failedPinChecks(own))
	require.Equal(t, "3 pins compared with their sources: 1 current, 0 stale, 2 held", pinSummary(t, own))
	ownSaas := findCheck(own, "pin currency of saas")
	require.Equal(t, "saas pins owner/saas at tag 0.0.121: 1 release behind the newest, 0.2.0 -- HELD until 2999-12-22: 0.2.0 is published only as a module package", ownSaas.Message)
	require.Empty(t, ownSaas.InheritedFrom)
	require.NotContains(t, reportJSON(t, own), "inherited_from")
}

// A hold is read from the revision the product imports. One the platform
// states only at a later revision holds nothing for a product still on the
// earlier one, and one the earlier revision stated is the one that applies.
func TestAnInheritedHoldIsTheOneOfTheImportedRevision(t *testing.T) {
	_, revisions := importedPlatform(t, unheldPlatform, heldPlatform("2999-12-22", "2999-12-15"))

	before := strictPins(t, product(t, revisions[0], ""))
	require.Equal(t, []string{codePinStale, codePinStale, codePinStale}, failedPinChecks(before),
		"saas and authority are unheld at the imported revision, and the import itself is behind")
	require.Equal(t, codePinStale, findCheck(before, "pin currency of saas").Code)
	require.Contains(t, findCheck(before, "pin currency of saas").Remediation, "in workspace platform-core")
	require.Empty(t, findDiagnostics(before, codePinHeld))

	after := strictPins(t, product(t, revisions[1], ""))
	require.Empty(t, failedPinChecks(after), reportJSON(t, after))
	require.Len(t, findDiagnostics(after, codePinHeld), 2)
}

// An inherited hold ends when its owner said it would.
func TestAnExpiredInheritedHoldIsStale(t *testing.T) {
	_, revisions := importedPlatform(t, heldPlatform("2000-01-01", "2999-12-15"))

	report := strictPins(t, product(t, revisions[0], ""))
	require.Equal(t, []string{codePinStale}, failedPinChecks(report))
	saas := findCheck(report, "pin currency of saas")
	require.Equal(t, codePinStale, saas.Code)
	require.Equal(t, checkStatusFail, saas.Status)
	require.Contains(t, saas.Message, "the hold imported workspace platform-core declares on it ended 2000-01-01 and no longer applies")
	require.Empty(t, saas.InheritedFrom)
	require.Equal(t, codePinHeld, findCheck(report, "pin currency of authority").Code, "the other hold still stands")
	require.Contains(t, pinSummary(t, report), "3 current, 1 stale, 1 held (1 by an imported workspace)")
}

// The importer cannot hold a pin it does not declare: not where the platform
// states no hold, and not to outlast the one the platform let end.
func TestAnImporterCannotInventOrExtendAHoldOnAnImportedPin(t *testing.T) {
	for name, platform := range map[string]func(string) string{
		"invented": unheldPlatform,
		"extended": heldPlatform("2000-01-01", "2000-01-01"),
	} {
		t.Run(name, func(t *testing.T) {
			authority, revisions := importedPlatform(t, platform)
			holds := fmt.Sprintf(platformHolds, "2999-12-22", authority, "2999-12-15")

			report := strictPins(t, product(t, revisions[0], holds))
			require.Equal(t, []string{codePinStale, codePinStale}, failedPinChecks(report), reportJSON(t, report))
			require.Empty(t, findDiagnostics(report, codePinHeld))
			invalid := findDiagnostics(report, codePinHoldInvalid)
			require.Len(t, invalid, 2)
			require.Equal(t, checkStatusWarn, invalid[0].Status)
			require.Contains(t, invalid[0].Message, "the hold on saas does not apply: its pin is declared by imported workspace platform-core")
			require.Contains(t, invalid[0].Remediation, "state the hold in workspace platform-core")
		})
	}
}

// What the importer does declare is still its own to hold: its solutions and
// the import pin itself, exactly as before.
func TestAnImporterStillHoldsThePinsItDeclares(t *testing.T) {
	_, revisions := importedPlatform(t, heldPlatform("2999-12-22", "2999-12-15"), heldPlatform("2999-12-23", "2999-12-15"))
	hold := fmt.Sprintf("pin-holds:\n    - name: platform-core\n      pin: %s\n      reason: the next platform revision is not qualified\n      until: 2999-01-01\n", revisions[0])

	report := strictPins(t, product(t, revisions[0], hold))
	require.Empty(t, failedPinChecks(report), reportJSON(t, report))
	platform := findCheck(report, "pin currency of workspace platform-core")
	require.Equal(t, codePinHeld, platform.Code)
	require.Empty(t, platform.InheritedFrom)
	require.Contains(t, platform.Message, "HELD until 2999-01-01: the next platform revision is not qualified")
	require.Contains(t, findCheck(report, "pin currency of saas").Message, "HELD until 2999-12-22 by imported workspace platform-core",
		"the saas hold is the imported revision's, not the tip's")
	require.Contains(t, pinSummary(t, report), "2 current, 0 stale, 3 held (2 by an imported workspace)")
}

// An inherited hold answers for one pin: the one its workspace declares, at
// the value it names. A pin the checked workspace declares itself — which is
// what overriding an imported module would be — has no imported hold.
func TestAnInheritedHoldCoversOnlyThePinItsWorkspaceDeclares(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	inherited := []pinHold{
		{Name: "saas", Pin: "0.0.121", Reason: "r", Until: "2026-12-22", from: "platform-core"},
		{Name: "authority", Pin: "abc", Reason: "r", Until: "2026-12-08", from: "platform-core"},
	}
	match := func(p currencyPin) (*pinHold, string) { return matchingInheritedHold(inherited, &p, now) }

	hold, ended := match(currencyPin{name: "saas", version: "0.0.121", declaredBy: "platform-core"})
	require.NotNil(t, hold)
	require.Empty(t, ended)

	hold, _ = match(currencyPin{name: "saas", version: "0.0.121"})
	require.Nil(t, hold, "the checked workspace declares this pin: nothing imported holds it")
	hold, _ = match(currencyPin{name: "saas", version: "0.0.120", declaredBy: "platform-core"})
	require.Nil(t, hold, "another value than the one held")
	hold, _ = match(currencyPin{name: "saas", version: "0.0.121", declaredBy: "another"})
	require.Nil(t, hold, "a pin another workspace declares")
	hold, ended = match(currencyPin{name: "authority", version: "abc", declaredBy: "platform-core"})
	require.Nil(t, hold)
	require.Equal(t, "2026-12-08", ended)

	// The hold of the checked workspace is the mirror image: never for a pin
	// an imported workspace declares.
	own := []pinHold{{Name: "saas", Pin: "0.0.121", Reason: "r", Until: "2999-01-01"}}
	hold, index := matchingHold(own, []bool{true}, &currencyPin{name: "saas", version: "0.0.121", declaredBy: "platform-core"})
	require.Nil(t, hold)
	require.Equal(t, -1, index)
}

// Restating an imported module to repin it is refused by the composition
// before any pin is judged, so there is no overriding pin for a hold to cover.
func TestRepinningAnImportedModuleIsNotACompositionToJudge(t *testing.T) {
	_, revisions := importedPlatform(t, heldPlatform("2999-12-22", "2999-12-15"))
	repinned := "modules:\n    - name: saas\n      source: owner/saas\n      version: \"0.0.120\"\n"

	report := strictPins(t, product(t, revisions[0], repinned))
	require.Equal(t, readinessStatusNotReady, report.Status)
	require.Contains(t, reportJSON(t, report), "conflicts with another declaration")
	require.Empty(t, findDiagnostics(report, codePinHeld))
}

// `update pins` says the same thing of an inherited pin as the check does.
func TestUpdatePinsNamesAnInheritedHold(t *testing.T) {
	_, revisions := importedPlatform(t, heldPlatform("2999-12-22", "2000-01-01"))
	dir := product(t, revisions[0], "")
	var out bytes.Buffer
	require.NoError(t, updatePins(composition.WithWorkspaceResolver(t.Context()), dir, true, &out))
	require.Contains(t, out.String(), "saas: held at 0.0.121 until 2999-12-22 by workspace platform-core (0.2.0 is published only as a module package)")
	require.Contains(t, out.String(), "authority (declared by workspace platform-core)")
	require.Contains(t, out.String(), "update in workspace platform-core")
}
