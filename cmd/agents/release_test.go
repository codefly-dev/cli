package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Masterminds/semver"
	"github.com/codefly-dev/cli/cmd/publish"
	"github.com/codefly-dev/core/resources"
	"github.com/google/go-github/v89/github"
)

// --- pure helpers --------------------------------------------------------

func TestBumpFrom(t *testing.T) {
	base := mustVersion(t, "1.2.3")
	for _, tc := range []struct {
		bump string
		want string
	}{
		{"", "1.2.4"},
		{"patch", "1.2.4"},
		{"minor", "1.3.0"},
		{"major", "2.0.0"},
	} {
		got, err := bumpFrom(base, tc.bump)
		if err != nil {
			t.Fatalf("bumpFrom(%q) error: %v", tc.bump, err)
		}
		if got.String() != tc.want {
			t.Fatalf("bumpFrom(%q) = %s, want %s", tc.bump, got.String(), tc.want)
		}
	}
	if _, err := bumpFrom(base, "sideways"); err == nil {
		t.Fatal("bumpFrom with invalid type = nil error, want failure")
	}
}

func TestMissingPlatforms(t *testing.T) {
	missing := missingPlatforms([]string{"linux_amd64", "linux_arm64"}, []string{"linux_amd64"})
	if len(missing) != 1 || missing[0] != "linux_arm64" {
		t.Fatalf("missingPlatforms = %v, want [linux_arm64]", missing)
	}
	if got := missingPlatforms([]string{"linux_amd64"}, []string{"linux_amd64", "darwin_arm64"}); len(got) != 0 {
		t.Fatalf("missingPlatforms = %v, want none", got)
	}
}

func TestReleasePRBodyIncludesPin(t *testing.T) {
	with := releasePRBody(&releaseOptions{pin: "v0.3.11"}, "0.1.0", "v0.1.1", nil)
	if !strings.Contains(with, "v0.3.11") {
		t.Fatalf("body = %q, want it to mention the pin", with)
	}
	without := releasePRBody(&releaseOptions{}, "0.1.0", "v0.1.1", nil)
	if strings.Contains(without, "pinned") {
		t.Fatalf("body = %q, want no pin line when --pin is unset", without)
	}
}

// --- version from the authoritative remote tag ---------------------------

func TestNextReleaseVersionBumpsFromRemoteTagNotManifest(t *testing.T) {
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	// The manifest lags (0.1.0) while origin already carries a newer tag.
	gitInRepo(t, dir, "tag", "v0.1.7")
	gitInRepo(t, dir, "push", "origin", "v0.1.7")

	manifest, err := publish.Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	target := &releaseTarget{workDir: dir}

	latest, err := target.latestRemoteTag(context.Background())
	if err != nil {
		t.Fatalf("latestRemoteTag: %v", err)
	}
	next, err := bumpFrom(releaseBase(manifest.Version, latest), "patch")
	if err != nil {
		t.Fatalf("bumpFrom: %v", err)
	}
	if next.String() != "0.1.8" {
		t.Fatalf("next = %s, want 0.1.8 (patch above remote tag v0.1.7, not manifest 0.1.0)", next.String())
	}
}

func TestNextReleaseVersionUsesManifestWhenNoTags(t *testing.T) {
	dir := t.TempDir()
	initAgentRepo(t, dir, "2.0.0")

	manifest, err := publish.Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	target := &releaseTarget{workDir: dir}

	latest, err := target.latestRemoteTag(context.Background())
	if err != nil {
		t.Fatalf("latestRemoteTag: %v", err)
	}
	if latest != nil {
		t.Fatalf("latestRemoteTag = %v, want nil (no tags pushed)", latest)
	}
	next, err := bumpFrom(releaseBase(manifest.Version, latest), "minor")
	if err != nil {
		t.Fatalf("bumpFrom: %v", err)
	}
	if next.String() != "2.1.0" {
		t.Fatalf("next = %s, want 2.1.0", next.String())
	}
}

// --- asset verification (fail loudly on a tag with no artifact) ----------

func TestVerifyPublishedAssetPassesWhenAssetShipped(t *testing.T) {
	shrinkPolls(t)
	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: []string{ciPlatform, "linux_arm64"}}})

	target := &releaseTarget{agent: &resources.Agent{Publisher: "codefly.dev", Name: "go"}}
	if err := target.verifyPublishedAsset(context.Background(), "0.1.1", "linux_arm64"); err != nil {
		t.Fatalf("verifyPublishedAsset = %v, want nil when the asset shipped", err)
	}
}

func TestVerifyPublishedAssetFailsWhenTagHasNoArtifact(t *testing.T) {
	shrinkPolls(t)
	// The tag exists as a release, but ships no downloadable asset at all.
	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: nil}})

	target := &releaseTarget{agent: &resources.Agent{Publisher: "codefly.dev", Name: "go"}}
	err := target.verifyPublishedAsset(context.Background(), "0.1.1", "")
	if err == nil {
		t.Fatal("verifyPublishedAsset = nil, want a loud failure for a tag with no artifact")
	}
	if !strings.Contains(err.Error(), "no usable artifact") {
		t.Fatalf("error = %q, want it to name the missing artifact", err)
	}
}

func TestVerifyPublishedAssetFailsWhenExtraPlatformMissing(t *testing.T) {
	shrinkPolls(t)
	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: []string{ciPlatform}}})

	target := &releaseTarget{agent: &resources.Agent{Publisher: "codefly.dev", Name: "go"}}
	err := target.verifyPublishedAsset(context.Background(), "0.1.1", "linux_arm64")
	if err == nil || !strings.Contains(err.Error(), "linux_arm64") {
		t.Fatalf("error = %v, want it to name the missing linux_arm64 asset", err)
	}
}

// --- target resolution ---------------------------------------------------

func TestResolveReleaseTargetRejectsNonAgentDir(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "info.codefly.yaml"), "version: 1.0.0\n")
	if _, _, err := resolveReleaseTarget(context.Background(), dir); err == nil {
		t.Fatal("resolveReleaseTarget on a non-agent repo = nil error, want rejection")
	}
}

func TestResolveReleaseTargetRejectsNonServiceKind(t *testing.T) {
	dir := t.TempDir()
	initAgentRepoKind(t, dir, "0.1.0", "codefly:module")
	_, _, err := resolveReleaseTarget(context.Background(), dir)
	if err == nil || !strings.Contains(err.Error(), "service agents") {
		t.Fatalf("resolveReleaseTarget = %v, want a service-only rejection", err)
	}
}

// --- end-to-end orchestration over a fake GitHub + real git repo ---------

func TestRunAgentReleaseHappyPath(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	origin := initAgentRepo(t, dir, "0.1.0")

	var gateCalledWith string
	restore := runReleaseGate
	runReleaseGate = func(_ context.Context, target *releaseTarget, options *releaseOptions) (*releaseSourceReport, error) {
		if !options.noAttestation {
			t.Fatal("--no-attestation was not forwarded to the release gate")
		}
		gateCalledWith = target.dir + "|" + options.pin
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })

	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: []string{ciPlatform}}})

	const mergeSHA = "0123456789abcdef0123456789abcdef01234567"
	var tagRefSHA string
	server := fakeGitHub(t, fakeGitHubState{mergeSHA: mergeSHA, capturedRefSHA: &tagRefSHA})
	useFakeGitHub(t, server)

	err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, pin: "v0.3.11", bump: "patch", noAttestation: true})
	if err != nil {
		t.Fatalf("runAgentRelease: %v", err)
	}

	if gateCalledWith != dir+"|v0.3.11" {
		t.Fatalf("gate called with %q, want the agent dir and pin BEFORE tagging", gateCalledWith)
	}
	if tagRefSHA != mergeSHA {
		t.Fatalf("tag ref created at %q, want the merge commit %q", tagRefSHA, mergeSHA)
	}
	// The release branch (with the bump) was pushed to origin...
	branches := gitInRepo(t, origin, "branch", "--list", "release/v0.1.1")
	if !strings.Contains(branches, "release/v0.1.1") {
		t.Fatalf("origin branches = %q, want release/v0.1.1 pushed", branches)
	}
	// ...and the operator's working tree is back on main.
	if head := strings.TrimSpace(gitInRepo(t, dir, "rev-parse", "--abbrev-ref", "HEAD")); head != "main" {
		t.Fatalf("HEAD = %q, want main after the release", head)
	}
}

func TestRunAgentReleaseNoWaitStopsAfterPR(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")

	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) { return nil, nil }
	t.Cleanup(func() { runReleaseGate = restore })

	var refCreated bool
	server := fakeGitHub(t, fakeGitHubState{mergeSHA: "deadbeef", refCreated: &refCreated})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true}); err != nil {
		t.Fatalf("runAgentRelease --no-wait: %v", err)
	}
	if refCreated {
		t.Fatal("--no-wait created a tag ref, want it to stop after opening the PR")
	}
}

// TestRunAgentReleaseResumesMergedPRViaList reproduces the finding that
// PullRequests.List omits the `merged` bool (pull-request-simple schema): a
// re-run against a merged-but-untagged PR must tag it, not error "closed
// without merging". The List body deliberately carries merged_at and no merged.
func TestRunAgentReleaseResumesMergedPRViaList(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")

	var gateCalled bool
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		gateCalled = true
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })

	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: []string{ciPlatform}}})

	const mergeSHA = "abc123abc123abc123abc123abc123abc123abcd"
	var tagRefSHA string
	server := fakeGitHub(t, fakeGitHubState{
		capturedRefSHA: &tagRefSHA,
		listByHead: map[string]string{
			// Merged PR as the list endpoint really returns it: merged_at set,
			// merge_commit_sha set, NO merged field.
			"release/v0.1.1": fmt.Sprintf(
				`[{"number":5,"state":"closed","merged_at":"2021-05-05T00:00:00Z","merge_commit_sha":%q,"html_url":"https://github.com/x/y/pull/5"}]`, mergeSHA),
		},
	})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"}); err != nil {
		t.Fatalf("runAgentRelease resume = %v, want it to tag the already-merged PR", err)
	}
	if gateCalled {
		t.Fatal("gate ran on resume; the release was already gated and merged")
	}
	if tagRefSHA != mergeSHA {
		t.Fatalf("tagged at %q, want the merged PR's merge commit %q", tagRefSHA, mergeSHA)
	}
}

// TestRunAgentReleaseTagsMergedReleaseAfterPull reproduces a release that was
// abandoned untagged: `--no-wait` opened the release PR for v0.1.1, a human
// merged it, the checkout was updated to main (so the manifest already says
// 0.1.1), and the command was re-run to tag and verify. It bumped from the
// manifest instead, opening a PR for v0.1.2 and leaving v0.1.1 untagged.
func TestRunAgentReleaseTagsMergedReleaseAfterPull(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	// The checkout after pulling the merged release commit.
	initAgentRepo(t, dir, "0.1.1")

	var gateCalled bool
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		gateCalled = true
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })

	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: []string{ciPlatform}}})

	const mergeSHA = "abc123abc123abc123abc123abc123abc123abcd"
	var tagRefSHA, tagRef string
	server := fakeGitHub(t, fakeGitHubState{
		capturedRefSHA: &tagRefSHA,
		capturedRef:    &tagRef,
		listByHead: map[string]string{
			"release/v0.1.1": fmt.Sprintf(
				`[{"number":5,"state":"closed","merged_at":"2021-05-05T00:00:00Z","merge_commit_sha":%q,"html_url":"https://github.com/x/y/pull/5"}]`, mergeSHA),
		},
	})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"}); err != nil {
		t.Fatalf("runAgentRelease = %v, want it to tag the merged v0.1.1", err)
	}
	if gateCalled {
		t.Fatal("gate ran; the merged release was already gated, and no new release is being cut")
	}
	if tagRefSHA != mergeSHA {
		t.Fatalf("tagged at %q, want the merged PR's merge commit %q", tagRefSHA, mergeSHA)
	}
	if tagRef != "refs/tags/v0.1.1" {
		t.Fatalf("created %q, want refs/tags/v0.1.1 (not a bump to v0.1.2)", tagRef)
	}
}

// closedUnmergedList is the list-endpoint body of a release PR closed unmerged.
const closedUnmergedList = `[{"number":230,"state":"closed","merged_at":null,"html_url":"https://github.com/x/y/pull/230"}]`

func noGate(t *testing.T) {
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) { return nil, nil }
	t.Cleanup(func() { runReleaseGate = restore })
}

// A closed-unmerged release PR whose branch is gone is a start-over state: the
// tool opens a fresh PR for the same version rather than refusing.
func TestRunAgentReleaseClosedUnmergedBranchGoneOpensNewPR(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	noGate(t)

	var prsCreated int
	server := fakeGitHub(t, fakeGitHubState{
		prsCreated: &prsCreated,
		listByHead: map[string]string{"release/v0.1.1": closedUnmergedList},
		createPR:   `{"number":231,"state":"open","html_url":"https://github.com/x/y/pull/231"}`,
	})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true}); err != nil {
		t.Fatalf("runAgentRelease = %v, want a fresh PR for v0.1.1 when the closed PR's branch is gone", err)
	}
	// Returning without an error is not opening a pull request.
	if prsCreated != 1 {
		t.Fatalf("%d pull requests were opened, want the one fresh PR", prsCreated)
	}
}

// With the branch still on origin the state is ambiguous: refuse, and say that
// the branch is what is left to delete.
func TestRunAgentReleaseClosedUnmergedBranchPresentRefuses(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	noGate(t)

	server := fakeGitHub(t, fakeGitHubState{
		listByHead:      map[string]string{"release/v0.1.1": closedUnmergedList},
		branchesPresent: []string{"release/v0.1.1"},
	})
	useFakeGitHub(t, server)

	err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true})
	if err == nil {
		t.Fatal("runAgentRelease = nil, want a refusal while the branch exists")
	}
	if !strings.Contains(err.Error(), "still exists; delete the branch") || strings.Contains(err.Error(), "close it out") {
		t.Fatalf("error %q does not name the outstanding remedy (delete the branch)", err)
	}
}

// An open release PR is resumed (not replaced), without consulting the branch.
func TestRunAgentReleaseOpenPRIsResumed(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	noGate(t)

	var refCreated bool
	var prsCreated int
	server := fakeGitHub(t, fakeGitHubState{
		refCreated: &refCreated,
		prsCreated: &prsCreated,
		listByHead: map[string]string{"release/v0.1.1": `[{"number":9,"state":"open","html_url":"https://github.com/x/y/pull/9"}]`},
	})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true}); err != nil {
		t.Fatalf("runAgentRelease = %v, want the open PR resumed", err)
	}
	if refCreated {
		t.Fatal("tagged while the PR was still open")
	}
	// Resumed, not replaced: a second pull request for the same release is
	// exactly what resuming exists to prevent.
	if prsCreated != 0 {
		t.Fatalf("%d pull requests were opened beside the open one", prsCreated)
	}
}

// A manifest ahead of the tags for any other reason (a hand bump, a first
// release) has no merged release PR of its own, and is bumped from as before.
func TestRunAgentReleaseBumpsFromManifestWithoutMergedRelease(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.1")

	var gateCalled bool
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		gateCalled = true
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })

	server := fakeGitHub(t, fakeGitHubState{})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true}); err != nil {
		t.Fatalf("runAgentRelease = %v", err)
	}
	if !gateCalled {
		t.Fatal("a new release must run the gate")
	}
}

// TestRunAgentReleaseResumeVerifiesUnpublishedTag reproduces the version-runaway
// finding: after a tag was cut through this flow but its asset never published,
// a re-run must re-verify that tag, not bump to a higher version.
func TestRunAgentReleaseResumeVerifiesUnpublishedTag(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	gitInRepo(t, dir, "tag", "v0.1.4")
	gitInRepo(t, dir, "push", "origin", "v0.1.4")

	var gateCalled bool
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		gateCalled = true
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })

	// v0.1.4 was tagged but shipped no asset.
	stubReleases(t, []releaseInfo{{version: "0.1.4", platforms: nil}})

	var refCreated bool
	server := fakeGitHub(t, fakeGitHubState{
		refCreated: &refCreated,
		listByHead: map[string]string{
			"release/v0.1.4": `[{"number":4,"state":"closed","merged_at":"2021-01-01T00:00:00Z","merge_commit_sha":"deadbeef","html_url":"https://github.com/x/y/pull/4"}]`,
		},
	})
	useFakeGitHub(t, server)

	err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"})
	if err == nil || !strings.Contains(err.Error(), "0.1.4") {
		t.Fatalf("err = %v, want a verify failure naming the unpublished tag v0.1.4", err)
	}
	if gateCalled {
		t.Fatal("gate ran; a re-run over an unpublished tag must verify it, not cut a new release")
	}
	if refCreated {
		t.Fatal("a new tag was created; the unpublished v0.1.4 must be verified, not superseded by v0.1.5")
	}
}

func stubTagRuns(t *testing.T, runs ...*github.WorkflowRun) {
	t.Helper()
	restore := tagReleaseRuns
	tagReleaseRuns = func(context.Context, string, string, string) ([]*github.WorkflowRun, error) { return runs, nil }
	t.Cleanup(func() { tagReleaseRuns = restore })
}

func tagRun(tag, status, conclusion string) *github.WorkflowRun {
	return &github.WorkflowRun{HeadBranch: github.Ptr(tag), Status: github.Ptr(status), Conclusion: github.Ptr(conclusion), HTMLURL: github.Ptr("https://github.com/x/y/actions/runs/7")}
}

// TestRunAgentReleaseAbandonCutsTheNextVersion: a tag whose release run failed
// for good (the tagged commit is wrong) never publishes. Without --abandon the
// command verifies it forever (TestRunAgentReleaseResumeVerifiesUnpublishedTag);
// with it, and the failed run as evidence, the next version is released.
func TestRunAgentReleaseAbandonCutsTheNextVersion(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.4")
	gitInRepo(t, dir, "tag", "v0.1.4")
	gitInRepo(t, dir, "push", "origin", "v0.1.4")

	var gateCalled bool
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		gateCalled = true
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })
	stubReleases(t, []releaseInfo{{version: "0.1.4", platforms: nil}})
	stubTagRuns(t, tagRun("v0.1.4", "completed", "failure"))

	prs := 0
	server := fakeGitHub(t, fakeGitHubState{
		prsCreated: &prs,
		createPR:   `{"number":5,"state":"open","html_url":"https://github.com/x/y/pull/5","head":{"ref":"release/v0.1.5"}}`,
		listByHead: map[string]string{
			"release/v0.1.4": `[{"number":4,"state":"closed","merged_at":"2021-01-01T00:00:00Z","merge_commit_sha":"deadbeef","html_url":"https://github.com/x/y/pull/4"}]`,
		},
	})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true, abandon: "v0.1.4"}); err != nil {
		t.Fatalf("runAgentRelease = %v", err)
	}
	if !gateCalled || prs != 1 {
		t.Fatalf("gate ran = %v, release PRs opened = %d; want the gate and one PR for v0.1.5", gateCalled, prs)
	}
}

// TestRunAgentReleaseTagsTheVersionCutPastAnAbandonedTag: once the next
// version's own release PR is merged, the decision to move past the dead tag
// is on the default branch. The re-run that tags it needs no --abandon, and
// does not wait on the abandoned tag again.
func TestRunAgentReleaseTagsTheVersionCutPastAnAbandonedTag(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	// The checkout after pulling the merged v0.1.5 release commit.
	initAgentRepo(t, dir, "0.1.5")
	gitInRepo(t, dir, "tag", "v0.1.4")
	gitInRepo(t, dir, "push", "origin", "v0.1.4")
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		t.Error("the gate ran: v0.1.5 was already gated and merged")
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })
	stubReleases(t, []releaseInfo{{version: "0.1.4", platforms: nil}, {version: "0.1.5", platforms: []string{ciPlatform}}})

	const mergeSHA = "abc123abc123abc123abc123abc123abc123abcd"
	var tagRef, tagRefSHA string
	server := fakeGitHub(t, fakeGitHubState{
		capturedRef:    &tagRef,
		capturedRefSHA: &tagRefSHA,
		listByHead: map[string]string{
			"release/v0.1.4": `[{"number":4,"state":"closed","merged_at":"2021-01-01T00:00:00Z","merge_commit_sha":"deadbeef","html_url":"https://github.com/x/y/pull/4"}]`,
			"release/v0.1.5": fmt.Sprintf(`[{"number":5,"state":"closed","merged_at":"2021-05-05T00:00:00Z","merge_commit_sha":%q,"html_url":"https://github.com/x/y/pull/5"}]`, mergeSHA),
		},
	})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"}); err != nil {
		t.Fatalf("runAgentRelease = %v, want v0.1.5 tagged", err)
	}
	if tagRef != "refs/tags/v0.1.5" || tagRefSHA != mergeSHA {
		t.Fatalf("tagged %q at %q, want refs/tags/v0.1.5 at the merge commit %q", tagRef, tagRefSHA, mergeSHA)
	}
}

// TestRunAgentReleaseAbandonNeedsEvidence: --abandon is refused whenever the
// tag could still publish, or is not the tag the operator thinks it is.
func TestRunAgentReleaseAbandonNeedsEvidence(t *testing.T) {
	cases := []struct {
		name, abandon, want string
		runs                []*github.WorkflowRun
	}{
		{"its run is still going", "v0.1.4", "still in_progress", []*github.WorkflowRun{tagRun("v0.1.4", "in_progress", "")}},
		{"its run succeeded", "v0.1.4", "succeeded", []*github.WorkflowRun{tagRun("v0.1.4", "completed", "success")}},
		{"one failed, one still going", "v0.1.4", "still queued", []*github.WorkflowRun{tagRun("v0.1.4", "completed", "failure"), tagRun("v0.1.4", "queued", "")}},
		{"no run has ended", "v0.1.4", "no release run", nil},
		{"another tag's failure is no evidence", "v0.1.4", "no release run", []*github.WorkflowRun{tagRun("v0.1.3", "completed", "failure")}},
		{"not the latest tag", "v0.1.3", "the latest tag is v0.1.4", []*github.WorkflowRun{tagRun("v0.1.3", "completed", "failure")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shrinkPolls(t)
			dir := t.TempDir()
			initAgentRepo(t, dir, "0.1.4")
			gitInRepo(t, dir, "tag", "v0.1.4")
			gitInRepo(t, dir, "push", "origin", "v0.1.4")
			restore := runReleaseGate
			runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
				t.Error("the gate ran: a refused abandon must not start a release")
				return nil, nil
			}
			t.Cleanup(func() { runReleaseGate = restore })
			stubReleases(t, []releaseInfo{{version: "0.1.4", platforms: nil}})
			stubTagRuns(t, tc.runs...)
			var refCreated bool
			server := fakeGitHub(t, fakeGitHubState{
				refCreated: &refCreated,
				listByHead: map[string]string{
					"release/v0.1.4": `[{"number":4,"state":"closed","merged_at":"2021-01-01T00:00:00Z","merge_commit_sha":"deadbeef","html_url":"https://github.com/x/y/pull/4"}]`,
				},
			})
			useFakeGitHub(t, server)

			err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true, abandon: tc.abandon})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if refCreated {
				t.Fatal("a tag was created by a refused abandon")
			}
		})
	}
}

// TestRunAgentReleaseAbandonRefusesAPublishedTag: a release that shipped is
// not abandoned, whatever its run says.
func TestRunAgentReleaseAbandonRefusesAPublishedTag(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.4")
	gitInRepo(t, dir, "tag", "v0.1.4")
	gitInRepo(t, dir, "push", "origin", "v0.1.4")
	stubReleases(t, []releaseInfo{{version: "0.1.4", platforms: []string{ciPlatform}}})
	stubTagRuns(t, tagRun("v0.1.4", "completed", "failure"))
	server := fakeGitHub(t, fakeGitHubState{listByHead: map[string]string{
		"release/v0.1.4": `[{"number":4,"state":"closed","merged_at":"2021-01-01T00:00:00Z","merge_commit_sha":"deadbeef","html_url":"https://github.com/x/y/pull/4"}]`,
	}})
	useFakeGitHub(t, server)

	err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true, abandon: "v0.1.4"})
	if err == nil || !strings.Contains(err.Error(), "shipped no asset") {
		t.Fatalf("err = %v, want a refusal: the tag shipped its asset", err)
	}
}

// TestRunAgentReleaseProceedsWhenLatestPublished is the other half: once the
// latest release IS fully published, a re-run cuts the next version (a re-tag
// cascade releases even without code changes).
func TestRunAgentReleaseProceedsWhenLatestPublished(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	gitInRepo(t, dir, "tag", "v0.1.4")
	gitInRepo(t, dir, "push", "origin", "v0.1.4")

	var gateCalled bool
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		gateCalled = true
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })

	stubReleases(t, []releaseInfo{
		{version: "0.1.4", platforms: []string{ciPlatform}},
		{version: "0.1.5", platforms: []string{ciPlatform}},
	})

	const mergeSHA = "5555555555555555555555555555555555555555"
	var tagRefSHA string
	server := fakeGitHub(t, fakeGitHubState{
		mergeSHA:       mergeSHA,
		capturedRefSHA: &tagRefSHA,
		listByHead: map[string]string{
			"release/v0.1.4": `[{"number":4,"state":"closed","merged_at":"2021-01-01T00:00:00Z","merge_commit_sha":"deadbeef","html_url":"https://github.com/x/y/pull/4"}]`,
			// release/v0.1.5 falls through to the default "[]".
		},
	})
	useFakeGitHub(t, server)

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"}); err != nil {
		t.Fatalf("runAgentRelease = %v, want it to cut v0.1.5 once v0.1.4 is published", err)
	}
	if !gateCalled {
		t.Fatal("gate did not run; a published latest release must not block the next one")
	}
	if tagRefSHA != mergeSHA {
		t.Fatalf("tagged at %q, want the new release's merge commit %q", tagRefSHA, mergeSHA)
	}
}

// TestOpenReleasePRDeletesRemoteBranchOnPRCreateFailure covers the partial-
// failure finding: if PR creation fails after the branch is pushed, the remote
// branch must be removed so a re-run isn't blocked by a non-fast-forward push.
func TestOpenReleasePRDeletesRemoteBranchOnPRCreateFailure(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	origin := initAgentRepo(t, dir, "0.1.0")

	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) { return nil, nil }
	t.Cleanup(func() { runReleaseGate = restore })

	server := fakeGitHub(t, fakeGitHubState{createPRStatus: http.StatusInternalServerError})
	useFakeGitHub(t, server)

	err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"})
	if err == nil {
		t.Fatal("runAgentRelease = nil, want the PR-create failure surfaced")
	}
	if branches := gitInRepo(t, origin, "branch", "--list", "release/v0.1.1"); strings.TrimSpace(branches) != "" {
		t.Fatalf("origin still has %q; a failed PR-create must delete the pushed branch", strings.TrimSpace(branches))
	}
	if head := strings.TrimSpace(gitInRepo(t, dir, "rev-parse", "--abbrev-ref", "HEAD")); head != "main" {
		t.Fatalf("HEAD = %q, want main after the aborted release", head)
	}
}

func TestAbortReleaseRestoresMainAndDeletesBranch(t *testing.T) {
	dir := t.TempDir()
	origin := initAgentRepo(t, dir, "0.1.0")
	gitInRepo(t, dir, "checkout", "-b", "release/v0.1.1")
	writeFile(t, filepath.Join(dir, "agent.codefly.yaml"), "publisher: codefly.dev\nkind: codefly:service\nname: go\nversion: 0.1.1\n")
	gitInRepo(t, dir, "commit", "-am", "release: v0.1.1")
	gitInRepo(t, dir, "push", "-u", "origin", "release/v0.1.1")
	// Leave an uncommitted change to prove abort force-restores.
	writeFile(t, filepath.Join(dir, "agent.codefly.yaml"), "dirty\n")

	target := &releaseTarget{workDir: dir}
	target.abortRelease("release/v0.1.1")

	if head := strings.TrimSpace(gitInRepo(t, dir, "rev-parse", "--abbrev-ref", "HEAD")); head != "main" {
		t.Fatalf("HEAD = %q, want main after abort", head)
	}
	if local := gitInRepo(t, dir, "branch", "--list", "release/v0.1.1"); strings.TrimSpace(local) != "" {
		t.Fatalf("local branch %q still exists after abort", strings.TrimSpace(local))
	}
	if remote := gitInRepo(t, origin, "branch", "--list", "release/v0.1.1"); strings.TrimSpace(remote) != "" {
		t.Fatalf("origin branch %q still exists after abort", strings.TrimSpace(remote))
	}
}

func TestAssertReleasableFailsWhenBehindOrigin(t *testing.T) {
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	// Origin advances one commit past local main.
	writeFile(t, filepath.Join(dir, "extra.txt"), "ahead\n")
	gitInRepo(t, dir, "add", "extra.txt")
	gitInRepo(t, dir, "commit", "-m", "second")
	gitInRepo(t, dir, "push", "origin", "main")
	gitInRepo(t, dir, "reset", "--hard", "HEAD~1")

	target := &releaseTarget{workDir: dir}
	err := target.assertReleasable(context.Background())
	if err == nil || !strings.Contains(err.Error(), "behind origin/main") {
		t.Fatalf("assertReleasable = %v, want a behind-origin refusal", err)
	}
}

func TestWaitForMergeSurfacesPermanentError(t *testing.T) {
	shrinkPolls(t)
	server := fakeGitHub(t, fakeGitHubState{getPR: `{"message":"Not Found"}`, getPRStatus: http.StatusNotFound})
	useFakeGitHub(t, server)

	target := &releaseTarget{owner: "codefly-dev", repo: "service-go"}
	_, err := target.waitForMerge(context.Background(), 1)
	if err == nil || !strings.Contains(err.Error(), "cannot read PR") {
		t.Fatalf("waitForMerge = %v, want a permanent-error surface, not a merge timeout", err)
	}
}

func TestCreateTagRefRejectsExistingTagAtDifferentSHA(t *testing.T) {
	server := fakeGitHub(t, fakeGitHubState{
		createRefStatus: http.StatusUnprocessableEntity,
		createRefBody:   `{"message":"Reference already exists"}`,
		getRefBody:      `{"ref":"refs/tags/v0.1.1","object":{"sha":"othersha"}}`,
	})
	useFakeGitHub(t, server)

	target := &releaseTarget{owner: "codefly-dev", repo: "service-go"}
	err := target.createTagRef(context.Background(), "v0.1.1", "intendedsha")
	if err == nil || !strings.Contains(err.Error(), "already exists at") {
		t.Fatalf("createTagRef = %v, want a conflict when the tag points elsewhere", err)
	}
}

func TestCreateTagRefIdempotentWhenTagAtSameSHA(t *testing.T) {
	server := fakeGitHub(t, fakeGitHubState{
		createRefStatus: http.StatusUnprocessableEntity,
		createRefBody:   `{"message":"Reference already exists"}`,
		getRefBody:      `{"ref":"refs/tags/v0.1.1","object":{"sha":"samesha"}}`,
	})
	useFakeGitHub(t, server)

	target := &releaseTarget{owner: "codefly-dev", repo: "service-go"}
	if err := target.createTagRef(context.Background(), "v0.1.1", "samesha"); err != nil {
		t.Fatalf("createTagRef = %v, want success when the tag already points at the merge commit", err)
	}
}

// --- test helpers --------------------------------------------------------

func shrinkPolls(t *testing.T) {
	t.Helper()
	mi, mt, ai, at := mergePollInterval, mergePollTimeout, assetPollInterval, assetPollTimeout
	mergePollInterval, mergePollTimeout = time.Millisecond, 200*time.Millisecond
	assetPollInterval, assetPollTimeout = time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() {
		mergePollInterval, mergePollTimeout, assetPollInterval, assetPollTimeout = mi, mt, ai, at
	})
}

func stubReleases(t *testing.T, releases []releaseInfo) {
	t.Helper()
	restore := fetchReleases
	fetchReleases = func(context.Context, *resources.Agent) ([]releaseInfo, error) { return releases, nil }
	t.Cleanup(func() { fetchReleases = restore })
}

func mustVersion(t *testing.T, v string) *semver.Version {
	t.Helper()
	parsed, err := semver.NewVersion(v)
	if err != nil {
		t.Fatalf("parse %q: %v", v, err)
	}
	return parsed
}

type fakeGitHubState struct {
	// listByHead maps a head branch ("release/v0.1.4") to the JSON array returned
	// for GET /pulls?head=owner:branch. A branch not present returns "[]".
	listByHead map[string]string
	// createPR is the JSON for POST /pulls; defaults to an open, unmerged PR #1.
	createPR string
	// createPRStatus, when non-zero, makes POST /pulls fail with that status.
	createPRStatus int
	// getPR / getPRStatus configure GET /pulls/{n}; defaults to a merged PR.
	getPR       string
	getPRStatus int
	mergeSHA    string

	// prsCreated counts the pull requests POST /pulls opened.
	prsCreated *int

	capturedRefSHA *string
	// capturedRef receives the ref POST /git/refs created ("refs/tags/v0.1.1").
	capturedRef *string
	refCreated  *bool
	// createRefStatus/createRefBody configure POST /git/refs (default 201).
	createRefStatus int
	createRefBody   string
	// getRefBody is the JSON for GET /git/ref/tags/{tag} (the 422 already-exists path).
	getRefBody string
	// branchesPresent lists branches that exist on origin; GET /git/ref/heads/{b}
	// is 404 for any other.
	branchesPresent []string
}

// fakeGitHub serves the platform calls a release makes: list + create PR, get
// PR, and create/get the tag ref. Behavior is config-driven so a test can model
// a fresh release, a merged-PR resume, an already-tagged release, or an error.
func fakeGitHub(t *testing.T, state fakeGitHubState) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/pulls") && r.Method == http.MethodGet:
			head := r.URL.Query().Get("head")
			_, branch, _ := strings.Cut(head, ":")
			body := "[]"
			if state.listByHead != nil {
				if b, ok := state.listByHead[branch]; ok {
					body = b
				}
			}
			_, _ = io.WriteString(w, body)
		case strings.HasSuffix(path, "/pulls") && r.Method == http.MethodPost:
			if state.createPRStatus != 0 {
				w.WriteHeader(state.createPRStatus)
				_, _ = io.WriteString(w, `{"message":"cannot create pull request"}`)
				return
			}
			if state.prsCreated != nil {
				*state.prsCreated++
			}
			body := state.createPR
			if body == "" {
				body = `{"number":1,"state":"open","html_url":"https://github.com/x/y/pull/1"}`
			}
			_, _ = io.WriteString(w, body)
		case strings.Contains(path, "/pulls/") && r.Method == http.MethodGet:
			if state.getPRStatus != 0 {
				w.WriteHeader(state.getPRStatus)
			}
			body := state.getPR
			if body == "" {
				body = fmt.Sprintf(`{"number":1,"state":"closed","merged":true,"merge_commit_sha":%q,"html_url":"https://github.com/x/y/pull/1"}`, state.mergeSHA)
			}
			_, _ = io.WriteString(w, body)
		case strings.HasSuffix(path, "/git/refs") && r.Method == http.MethodPost:
			var body struct{ SHA, Ref string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if state.capturedRefSHA != nil {
				*state.capturedRefSHA = body.SHA
			}
			if state.capturedRef != nil {
				*state.capturedRef = body.Ref
			}
			if state.refCreated != nil {
				*state.refCreated = true
			}
			status := state.createRefStatus
			if status == 0 {
				status = http.StatusCreated
			}
			w.WriteHeader(status)
			out := state.createRefBody
			if out == "" {
				out = `{"ref":"refs/tags/v0.1.1"}`
			}
			_, _ = io.WriteString(w, out)
		case strings.Contains(path, "/git/ref/heads/") && r.Method == http.MethodGet:
			_, branch, _ := strings.Cut(path, "/git/ref/heads/")
			for _, b := range state.branchesPresent {
				if b == branch {
					_, _ = io.WriteString(w, `{"ref":"refs/heads/`+b+`","object":{"sha":"abc"}}`)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
		case strings.Contains(path, "/git/ref/") && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, state.getRefBody)
		default:
			t.Errorf("unexpected request %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func useFakeGitHub(t *testing.T, server *httptest.Server) {
	t.Helper()
	t.Cleanup(server.Close)
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_API_URL", server.URL+"/api/v3/")
}

func initAgentRepo(t *testing.T, dir, version string) (origin string) {
	return initAgentRepoKind(t, dir, version, serviceAgentKind)
}

func initAgentRepoKind(t *testing.T, dir, version, kind string) (origin string) {
	t.Helper()
	originDir := t.TempDir()
	gitInRepo(t, originDir, "init", "--bare", "-b", "main")
	// The push below makes the receiving repo fork `git maintenance run --auto
	// --detach`, which outlives the test and keeps writing under objects/ while
	// t.TempDir's cleanup unlinks it — failing the test with "directory not
	// empty" for reasons unrelated to anything it asserts.
	gitInRepo(t, originDir, "config", "receive.autogc", "false")
	gitInRepo(t, dir, "init", "-b", "main")
	gitInRepo(t, dir, "remote", "add", "origin", originDir)
	gitInRepo(t, dir, "config", "commit.gpgsign", "false")
	gitInRepo(t, dir, "config", "tag.gpgsign", "false")
	gitInRepo(t, dir, "config", "user.email", "test@example.com")
	gitInRepo(t, dir, "config", "user.name", "Test")

	manifest := fmt.Sprintf("publisher: codefly.dev\nkind: %s\nname: go\nversion: %s\n", kind, version)
	writeFile(t, filepath.Join(dir, "agent.codefly.yaml"), manifest)
	gitInRepo(t, dir, "add", "agent.codefly.yaml")
	gitInRepo(t, dir, "commit", "-m", "seed")
	gitInRepo(t, dir, "push", "-u", "origin", "main")
	return originDir
}

func gitInRepo(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}

// mergedBumpRepo is the service-postgres state: v0.1.0 tagged, and a bump of
// the manifest to 0.1.1 merged to main by something other than this flow.
// pushed=false leaves the bump local only, so origin/main never saw it.
func mergedBumpRepo(t *testing.T, tagged string, pushed bool) (dir, bumpSHA string) {
	t.Helper()
	dir = t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	gitInRepo(t, dir, "tag", tagged)
	gitInRepo(t, dir, "push", "origin", tagged)
	writeFile(t, filepath.Join(dir, "agent.codefly.yaml"), "publisher: codefly.dev\nkind: "+serviceAgentKind+"\nname: go\nversion: 0.1.1\n")
	gitInRepo(t, dir, "commit", "-am", "release: v0.1.1")
	if pushed {
		gitInRepo(t, dir, "push", "origin", "main")
	}
	return dir, strings.TrimSpace(gitInRepo(t, dir, "rev-parse", "HEAD"))
}

func attest(t *testing.T, ok bool) {
	restore := attestMergedCommit
	attestMergedCommit = func(context.Context, *releaseTarget, string) (bool, error) { return ok, nil }
	t.Cleanup(func() { attestMergedCommit = restore })
}

// The manifest on main is above the latest tag with no release PR of this
// flow's: tag the commit that set the version, do not bump to v0.1.2.
func TestRunAgentReleaseTagsMergedBumpOpenedElsewhere(t *testing.T) {
	shrinkPolls(t)
	dir, bumpSHA := mergedBumpRepo(t, "v0.1.0", true)
	noGate(t)
	attest(t, true)
	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: []string{ciPlatform}}})

	var tagRefSHA, tagRef string
	useFakeGitHub(t, fakeGitHub(t, fakeGitHubState{capturedRefSHA: &tagRefSHA, capturedRef: &tagRef}))

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"}); err != nil {
		t.Fatalf("runAgentRelease = %v, want the merged v0.1.1 tagged", err)
	}
	if tagRef != "refs/tags/v0.1.1" || tagRefSHA != bumpSHA {
		t.Fatalf("tagged %q at %q, want refs/tags/v0.1.1 at the bump commit %q", tagRef, tagRefSHA, bumpSHA)
	}
}

// A manifest at or below the latest tag has nothing merged to tag: the normal
// bump path runs (gate, PR) and nothing is tagged.
func TestRunAgentReleaseManifestAtTagBumpsNormally(t *testing.T) {
	shrinkPolls(t)
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	gitInRepo(t, dir, "tag", "v0.1.0")
	gitInRepo(t, dir, "push", "origin", "v0.1.0")
	var gateCalled bool
	restore := runReleaseGate
	runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
		gateCalled = true
		return nil, nil
	}
	t.Cleanup(func() { runReleaseGate = restore })
	// Restored to what it was: the cleanup used to install a second stand-in
	// that answered false, which every later test of this binary then ran
	// against in place of the real attestation.
	restoreAttestation := attestMergedCommit
	attestMergedCommit = func(context.Context, *releaseTarget, string) (bool, error) {
		t.Fatal("attestation consulted for a manifest that is not above the tag")
		return false, nil
	}
	t.Cleanup(func() { attestMergedCommit = restoreAttestation })

	var refCreated bool
	useFakeGitHub(t, fakeGitHub(t, fakeGitHubState{refCreated: &refCreated}))

	if err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true}); err != nil {
		t.Fatalf("runAgentRelease = %v", err)
	}
	if !gateCalled || refCreated {
		t.Fatalf("gateCalled=%v refCreated=%v, want the normal bump path and no tag", gateCalled, refCreated)
	}
}

// Above the tag but not resumable: refuse, naming the version and the tag, and
// neither bump (gate) nor tag.
func TestRunAgentReleaseMergedBumpRefusesWhenUnresumable(t *testing.T) {
	for name, tc := range map[string]struct {
		pushed, attested bool
		want             string
	}{
		"bump not on origin/main": {pushed: false, attested: true, want: "not level with origin/main"},
		"gates never attested":    {pushed: true, attested: false, want: "ci workflow is attested"},
	} {
		t.Run(name, func(t *testing.T) {
			shrinkPolls(t)
			dir, _ := mergedBumpRepo(t, "v0.1.0", tc.pushed)
			var gateCalled, refCreated bool
			restore := runReleaseGate
			runReleaseGate = func(context.Context, *releaseTarget, *releaseOptions) (*releaseSourceReport, error) {
				gateCalled = true
				return nil, nil
			}
			t.Cleanup(func() { runReleaseGate = restore })
			attest(t, tc.attested)
			useFakeGitHub(t, fakeGitHub(t, fakeGitHubState{refCreated: &refCreated}))

			err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true})
			if err == nil || !strings.Contains(err.Error(), "0.1.1") || !strings.Contains(err.Error(), "v0.1.0") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want a refusal naming 0.1.1, v0.1.0 and %q", err, tc.want)
			}
			if gateCalled || refCreated {
				t.Fatalf("gateCalled=%v refCreated=%v, want neither a bump nor a tag", gateCalled, refCreated)
			}
		})
	}
}

func writeManifest(t *testing.T, dir, version, extra string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "agent.codefly.yaml"), "publisher: codefly.dev\nkind: "+serviceAgentKind+"\nname: go\nversion: "+version+"\n"+extra)
}

func head(t *testing.T, dir string) string {
	return strings.TrimSpace(gitInRepo(t, dir, "rev-parse", "HEAD"))
}

func tagMerged(t *testing.T, dir string) (tagged string, err error) {
	shrinkPolls(t)
	noGate(t)
	attest(t, true)
	stubReleases(t, []releaseInfo{{version: "0.1.1", platforms: []string{ciPlatform}}})
	var sha string
	useFakeGitHub(t, fakeGitHub(t, fakeGitHubState{capturedRefSHA: &sha}))
	err = runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch"})
	return sha, err
}

// A --no-ff merge of the bump branch is a first-parent merge commit; it, not
// the branch's own commit, is what main moved to.
func TestRunAgentReleaseMergedBumpMergeCommit(t *testing.T) {
	dir := t.TempDir()
	initAgentRepo(t, dir, "0.1.0")
	gitInRepo(t, dir, "tag", "v0.1.0")
	gitInRepo(t, dir, "push", "origin", "v0.1.0")
	gitInRepo(t, dir, "checkout", "-q", "-b", "bump")
	writeManifest(t, dir, "0.1.1", "")
	gitInRepo(t, dir, "commit", "-qam", "release: v0.1.1")
	gitInRepo(t, dir, "checkout", "-q", "main")
	gitInRepo(t, dir, "merge", "--no-ff", "-q", "-m", "Merge bump", "bump")
	gitInRepo(t, dir, "push", "origin", "main")
	got, err := tagMerged(t, dir)
	if err != nil || got != head(t, dir) {
		t.Fatalf("tagged %q, err %v; want the merge commit %q", got, err, head(t, dir))
	}
}

// A later commit that touches the manifest without moving the version (a core
// pin) must not be mistaken for the bump.
func TestRunAgentReleaseMergedBumpIgnoresLaterPin(t *testing.T) {
	dir, bumpSHA := mergedBumpRepo(t, "v0.1.0", true)
	writeManifest(t, dir, "0.1.1", "# pin\n")
	gitInRepo(t, dir, "commit", "-qam", "pin: core")
	gitInRepo(t, dir, "push", "origin", "main")
	got, err := tagMerged(t, dir)
	if err != nil || got != bumpSHA {
		t.Fatalf("tagged %q, err %v; want the bump commit %q, not the later pin", got, err, bumpSHA)
	}
}

// The checkout still says 0.1.1 while main already moved to 0.1.2: the commit
// that REMOVED 0.1.1 must not be tagged as v0.1.1.
func TestRunAgentReleaseMergedBumpRefusesStaleCheckout(t *testing.T) {
	dir, _ := mergedBumpRepo(t, "v0.1.0", true)
	other := t.TempDir()
	gitInRepo(t, other, "clone", "-q", strings.TrimSpace(gitInRepo(t, dir, "remote", "get-url", "origin")), ".")
	gitInRepo(t, other, "config", "commit.gpgsign", "false")
	writeManifest(t, other, "0.1.2", "")
	gitInRepo(t, other, "commit", "-qam", "release: v0.1.2")
	gitInRepo(t, other, "push", "-q", "origin", "main")
	var refCreated bool
	shrinkPolls(t)
	noGate(t)
	attest(t, true)
	useFakeGitHub(t, fakeGitHub(t, fakeGitHubState{refCreated: &refCreated}))
	err := runAgentRelease(context.Background(), &releaseOptions{dir: dir, bump: "patch", noWait: true})
	if err == nil || !strings.Contains(err.Error(), "origin has 0.1.2, local has 0.1.1") || refCreated {
		t.Fatalf("err %v refCreated %v; want a stale-checkout refusal and no tag", err, refCreated)
	}
}
