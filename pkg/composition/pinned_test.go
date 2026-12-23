package composition

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/codefly-dev/cli/pkg/composition/pinnedfixture"
	corecomposition "github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

// removeReadOnlyTree deletes root, a materialized module cache directory the
// Materializer chmods read-only (0o555) after promotion — plain os.RemoveAll
// cannot unlink entries inside a directory it has no write permission on.
func removeReadOnlyTree(root string) error {
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(path, 0o755)
		}
		return nil
	})
	return os.RemoveAll(root)
}

// A workspace author writing the repository with a trailing ".git" (the
// exact form PinnedSourceURL itself produces for a bare "owner/repo" source
// elsewhere in this codebase) must still verify successfully: the producer's
// provenance.Repository never carries ".git", so an un-normalized trust
// config would resolve the package identity (matching loosely) and then fail
// VerifyRelease's byte-for-byte comparison (matching strictly) — a
// self-contradictory, confusing failure for what is really the same
// repository.
func TestResolvePinnedModuleAcceptsGitSuffixedTrustRepository(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	doc := fmt.Sprintf(`name: quill
layout: modules
module-trust:
  repositories:
    %s: %s.git
  signers:
    %s:
      %s: %q
`, pinnedfixture.PackageID, pinnedfixture.RepositoryURL(), pinnedfixture.PackageID, pinnedfixture.Signer, fixture.SignerKeyBase64())
	require.NoError(t, os.WriteFile(filepath.Join(workspaceDir, resources.WorkspaceConfigurationName), []byte(doc), 0o644))
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"}

	resolved, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(resolved.Dir, corecomposition.PackageManifestFileName))
}

func TestResolvePinnedModuleVerifiesAndMaterializes(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	pinnedfixture.WriteWorkspace(t, workspaceDir, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"}

	resolved, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(resolved.Dir, corecomposition.PackageManifestFileName))
	require.Equal(t, pinnedfixture.PackageID, resolved.Package)
	require.Equal(t, "0.1.0", resolved.Version)

	requestsAfterFirst := fixture.Requests()
	resolved2, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)
	require.Equal(t, resolved.Dir, resolved2.Dir)
	require.Equal(t, requestsAfterFirst, fixture.Requests(), "a cached exact version must not hit the network again")
}

// A `module:` field naming a subpath the package doesn't actually contain
// must fail immediately with a clear error, both when the package is fetched
// fresh and when it is served from the no-network cache hit — not succeed
// with a PinnedResolution pointing at a directory that doesn't exist, which
// would only surface as a much less specific failure later when `run`
// actually tries to load the module.
func TestResolvePinnedModuleRejectsMissingModuleSubpath(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	pinnedfixture.WriteWorkspace(t, workspaceDir, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0", Module: "does-not-exist"}

	_, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.ErrorContains(t, err, "module subpath")

	// The package itself verified and materialized fine — only ref.Module is
	// wrong — so the second attempt must raise the same error from the
	// no-network cache-hit path rather than re-fetching from GitHub.
	requestsAfterFirst := fixture.Requests()
	_, err = ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.ErrorContains(t, err, "module subpath")
	require.Equal(t, requestsAfterFirst, fixture.Requests(), "the cached, already-verified package must not be re-fetched")
}

// The no-network fast path must not trust a cached directory on manifest
// identity alone: content modified after materialization (bypassing the
// read-only permissions Materialize leaves the tree with, exactly as
// corruption or a local compromise would) must be detected and force a real
// re-verification, restoring the genuine content, rather than being served
// silently forever.
func TestResolvePinnedModuleDetectsCacheTampering(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	pinnedfixture.WriteWorkspace(t, workspaceDir, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"}

	resolved, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)

	tamperedFile := filepath.Join(resolved.Dir, "services", "frontend.txt")
	require.NoError(t, os.Chmod(filepath.Dir(tamperedFile), 0o755))
	require.NoError(t, os.Chmod(tamperedFile, 0o644))
	require.NoError(t, os.WriteFile(tamperedFile, []byte("tampered"), 0o644))

	requestsBeforeSecond := fixture.Requests()
	resolved2, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)
	require.Greater(t, fixture.Requests(), requestsBeforeSecond,
		"a tampered cache entry must not be trusted without a network re-verification")

	content, err := os.ReadFile(filepath.Join(resolved2.Dir, "services", "frontend.txt"))
	require.NoError(t, err)
	require.Equal(t, "frontend", string(content), "the tampered file must be restored to the verified content")
}

func TestResolvePinnedModuleRejectsUntrustedSigner(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	doc := fmt.Sprintf(`name: quill
layout: modules
module-trust:
  repositories:
    %s: %s
  signers: {}
`, pinnedfixture.PackageID, pinnedfixture.RepositoryURL())
	require.NoError(t, os.WriteFile(filepath.Join(workspaceDir, resources.WorkspaceConfigurationName), []byte(doc), 0o644))
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"}

	_, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.Error(t, err)
	require.ErrorIs(t, err, corecomposition.ErrSignature)

	_, statErr := os.Stat(filepath.Join(workspaceDir, ".codefly", "cache", "modules"))
	require.True(t, os.IsNotExist(statErr), "an untrusted signature must materialize nothing")
}

func TestModuleTrustDoesNotAuthorizeSignersAcrossPackages(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)
	dir := t.TempDir()
	doc := fmt.Sprintf(`name: consumer
module-trust:
  repositories:
    %s: %s
    example/other: https://github.com/example/other
  signers:
    example/other:
      %s: %q
`, pinnedfixture.PackageID, pinnedfixture.RepositoryURL(), pinnedfixture.Signer, fixture.SignerKeyBase64())
	require.NoError(t, os.WriteFile(filepath.Join(dir, resources.WorkspaceConfigurationName), []byte(doc), 0o600))
	_, err := ResolvePinnedModule(t.Context(), dir, &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"})
	require.ErrorIs(t, err, corecomposition.ErrSignature)
	require.NoDirExists(t, filepath.Join(dir, ".codefly", "cache", "modules"))
}

func TestModuleTrustRejectsFlatAndMalformedSigningKeys(t *testing.T) {
	for _, signers := range []string{"    shared: key\n", "    example/module:\n      signer: invalid-base64!\n"} {
		t.Run(signers, func(t *testing.T) {
			dir := t.TempDir()
			doc := "name: consumer\nmodule-trust:\n  signers:\n" + signers
			require.NoError(t, os.WriteFile(filepath.Join(dir, resources.WorkspaceConfigurationName), []byte(doc), 0o600))
			trust, _, err := LoadModuleTrust(dir)
			require.Error(t, err)
			require.Nil(t, trust)
		})
	}
}

func TestResolvePinnedModuleRejectsMovedTag(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	pinnedfixture.WriteWorkspace(t, workspaceDir, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"}

	// A first resolve succeeds and records the release's digest and peeled
	// commit in the resolved index.
	first, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)

	// The remote re-tags module-package/v0.1.0 at an entirely different,
	// internally self-consistent commit and content. Evicting only the cached
	// directory (not the resolved index) forces a network re-fetch while
	// keeping the previously recorded digest/commit to compare against.
	fixture.AddReleaseAt(t, "0.1.0", strings.Repeat("b", 40), "retagged")
	cacheDir, err := corecomposition.NewMaterializer(workspaceDir).CachePath(first.Digest)
	require.NoError(t, err)
	require.NoError(t, removeReadOnlyTree(cacheDir))

	_, err = ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.Error(t, err)
	require.ErrorIs(t, err, corecomposition.ErrMovedTag)
}

// A plain release sharing the same "v*" tag namespace (a deploy-counter tag,
// carrying no module-package assets) must never be picked as a candidate
// module-package version, even when its version number would otherwise
// satisfy the constraint and numerically outrank every real candidate.
func TestResolvePinnedModuleConstraintPicksHighestPackageTrack(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.AddRelease(t, "0.2.0")
	fixture.AddPlainRelease("v0.5.0")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	pinnedfixture.WriteWorkspace(t, workspaceDir, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: ">=0.1.0"}

	resolved, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)
	require.Equal(t, "0.2.0", resolved.Version)
}

// Two concurrent resolutions of *different* package versions must not lose
// either one's entry: a naive read-whole-map/set-one-key/write-whole-map
// cycle with no locking would let the second writer's full-map write clobber
// whatever the first had just added, silently disabling moved-tag detection
// for the lost entry.
func TestWriteResolvedIndexConcurrentWritesDoNotLoseEntries(t *testing.T) {
	root := t.TempDir()
	const count = 20
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			packageID := fmt.Sprintf("owner/pkg%d", i)
			err := writeResolvedIndex(context.Background(), root, packageID, "1.0.0", resolvedEntry{
				Digest: fmt.Sprintf("sha256:%064d", i),
				Commit: strings.Repeat("a", 40),
			})
			require.NoError(t, err)
		}(i)
	}
	wg.Wait()

	for i := range count {
		packageID := fmt.Sprintf("owner/pkg%d", i)
		entry, ok := readResolvedIndex(root, packageID, "1.0.0")
		if !ok {
			t.Fatalf("entry for %s@1.0.0 was lost to a concurrent write", packageID)
		}
		require.Equal(t, fmt.Sprintf("sha256:%064d", i), entry.Digest)
	}
}

// Some producers publish the module-package track under a literal
// "module-package/v"+version tag rather than a plain "v"+version tag with the
// package assets attached — GitHubResolver.Resolve can only ever fetch the
// latter, so ResolvePinnedModule must still succeed against the former via
// its Fetch fallback, both for an exact pin and for constraint/latest
// resolution (which must also list literally-prefixed releases as
// candidates).
func TestResolvePinnedModuleFetchesModulePackagePrefixedTag(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddPrefixedRelease(t, "0.3.0", pinnedfixture.Commit, "prefixed")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	pinnedfixture.WriteWorkspace(t, workspaceDir, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.3.0"}

	resolved, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(resolved.Dir, corecomposition.PackageManifestFileName))
}

func TestResolvePinnedModuleConstraintListsModulePackagePrefixedTags(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.AddPrefixedRelease(t, "0.4.0", pinnedfixture.Commit, "prefixed")
	fixture.UseGitHub(t)

	workspaceDir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, workspaceDir)
	pinnedfixture.WriteWorkspace(t, workspaceDir, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: ">=0.1.0"}

	resolved, err := ResolvePinnedModule(context.Background(), workspaceDir, ref)
	require.NoError(t, err)
	require.Equal(t, "0.4.0", resolved.Version)
}

// A moved tag must be caught the first time a *different* workspace (or, in
// practice, a different git worktree of the same solution) resolves the same
// package version — not just in the workspace that happened to resolve it
// first — since the resolved-version index is global rather than scoped to
// the materializer's per-workspace cache directory.
func TestResolvePinnedModuleMovedTagDetectedAcrossWorkspaces(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	fixture := pinnedfixture.New(t)
	fixture.AddRelease(t, "0.1.0")
	fixture.UseGitHub(t)

	firstWorkspace := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, firstWorkspace)
	pinnedfixture.WriteWorkspace(t, firstWorkspace, fixture)
	ref := &resources.ModuleReference{Name: "saas", Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"}
	_, err := ResolvePinnedModule(context.Background(), firstWorkspace, ref)
	require.NoError(t, err)

	// The remote re-tags v0.1.0 at a different, internally self-consistent
	// commit and content.
	fixture.AddReleaseAt(t, "0.1.0", strings.Repeat("b", 40), "retagged")

	secondWorkspace := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, secondWorkspace)
	pinnedfixture.WriteWorkspace(t, secondWorkspace, fixture)
	_, err = ResolvePinnedModule(context.Background(), secondWorkspace, ref)
	require.Error(t, err)
	require.ErrorIs(t, err, corecomposition.ErrMovedTag)
}

// The unverified-clone choice must come from an explicit statement — the user's
// directive or the record — never from what the resolved path happens to look
// like. Inferring it from a cache-root prefix silently downgraded a verified
// module to an unverified clone whenever the workspace itself sat inside that
// cache root (a materialized module repo is a workspace, so `run` inside one is
// a real layout).
func TestResolutionModeFor(t *testing.T) {
	cacheShapedPath := filepath.Join(t.TempDir(), ".codefly", "modules", "owner", "repo", "v1.0.0")
	for _, tc := range []struct {
		name      string
		version   string
		directive *resources.ModuleResolveDirective
		recorded  *ResolutionReceipt
		declared  WorkspaceResolution
		want      ResolutionMode
	}{
		{name: "bare reference, nothing recorded", want: ResolutionModeVerified},
		{
			// No package is published at a commit, so nothing — not an opt-in,
			// not a declaration — can make a commit pin resolve any other way.
			name:      "a commit pin resolves by its commit whatever else says",
			version:   "0123456789abcdef0123456789abcdef01234567",
			directive: &resources.ModuleResolveDirective{Pinned: true},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeOverlayVerified},
			declared:  WorkspaceResolutionGit,
			want:      ResolutionModeCommit,
		},
		{name: "a short SHA is not a commit pin", version: "0123456", want: ResolutionModeVerified},
		{name: "bare reference, recorded", recorded: &ResolutionReceipt{Mode: ResolutionModeGit}, want: ResolutionModeGit},
		{
			name:      "git opts in",
			directive: &resources.ModuleResolveDirective{Git: true},
			want:      ResolutionModeGit,
		},
		{
			name:      "pinned revokes a recorded opt-out",
			directive: &resources.ModuleResolveDirective{Pinned: true},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeGit},
			want:      ResolutionModeOverlayVerified,
		},
		{
			name:      "cache-shaped path is not by itself an opt-in",
			directive: &resources.ModuleResolveDirective{Path: cacheShapedPath},
			want:      ResolutionModeVerified,
		},
		{
			name:      "recorded clone path stays a clone",
			directive: &resources.ModuleResolveDirective{Path: cacheShapedPath},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeGit, Path: cacheShapedPath},
			want:      ResolutionModeGit,
		},
		{
			name:      "user checkout is not recorded, so not a clone",
			directive: &resources.ModuleResolveDirective{Path: "/home/me/checkout"},
			want:      ResolutionModeVerified,
		},
		{
			name:      "a verified receipt keeps the module verified",
			directive: &resources.ModuleResolveDirective{Path: cacheShapedPath},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeVerified, Path: cacheShapedPath},
			want:      ResolutionModeVerified,
		},
		{
			name:     "committed declaration resolves by clone with no overlay at all",
			declared: WorkspaceResolutionGit,
			want:     ResolutionModeDeclaredGit,
		},
		{
			// The CLI has replaced the declaration's answer with a path; the
			// declaration is still in the committed manifest and still governs.
			name:      "the declaration survives the path the CLI wrote for it",
			directive: &resources.ModuleResolveDirective{Path: cacheShapedPath},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeDeclaredGit, Path: cacheShapedPath},
			declared:  WorkspaceResolutionGit,
			want:      ResolutionModeDeclaredGit,
		},
		{
			// The producer now publishes a package: dropping the key is the whole
			// edit, so the receipt must not keep the module on the clone.
			name:      "dropping the declaration returns the module to verified",
			directive: &resources.ModuleResolveDirective{Path: cacheShapedPath},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeDeclaredGit, Path: cacheShapedPath},
			want:      ResolutionModeVerified,
		},
		{
			name:      "an overlay pinned directive overrides the declaration on this machine",
			directive: &resources.ModuleResolveDirective{Pinned: true},
			declared:  WorkspaceResolutionGit,
			want:      ResolutionModeOverlayVerified,
		},
		{
			// `run` must replace `pinned: true` with the path it produced, so
			// without the receipt carrying the opt-in the declaration would take
			// the module back on the very next run and the override would last
			// exactly one successful run.
			name:      "the overlay opt-in survives the path the CLI wrote for it",
			directive: &resources.ModuleResolveDirective{Path: cacheShapedPath},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeOverlayVerified, Path: cacheShapedPath},
			declared:  WorkspaceResolutionGit,
			want:      ResolutionModeOverlayVerified,
		},
		{
			// A module that merely happens to be verified is not an opt-in, so
			// adding the declaration does move it onto the clone.
			name:      "a defaulted verified receipt does not outrank a new declaration",
			directive: &resources.ModuleResolveDirective{Path: cacheShapedPath},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeVerified, Path: cacheShapedPath},
			declared:  WorkspaceResolutionGit,
			want:      ResolutionModeDeclaredGit,
		},
		{
			name:      "an overlay git directive revokes a recorded opt-in",
			directive: &resources.ModuleResolveDirective{Git: true},
			recorded:  &ResolutionReceipt{Mode: ResolutionModeOverlayVerified},
			want:      ResolutionModeGit,
		},
		{
			name:      "an overlay git directive outranks the declaration and is recorded as its own mode",
			directive: &resources.ModuleResolveDirective{Git: true},
			declared:  WorkspaceResolutionGit,
			want:      ResolutionModeGit,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolutionModeFor(&resources.ModuleReference{Name: "saas", Version: tc.version}, tc.directive, tc.recorded, tc.declared); got != tc.want {
				t.Fatalf("ResolutionModeFor = %v, want %v", got, tc.want)
			}
		})
	}
}

// The side-parse is the only thing standing between the committed declaration
// and core's non-strict yaml, which drops what it does not know.
func TestLoadModuleResolutions(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, resources.WorkspaceConfigurationName), []byte(body), 0o600))
		return dir
	}

	declared, err := LoadModuleResolutions(write(t, `name: platform
module-resolution:
    saas: git
modules:
    - name: saas
      source: owner/saas
      version: "0.0.68"
`))
	require.NoError(t, err)
	require.Equal(t, map[string]WorkspaceResolution{"saas": WorkspaceResolutionGit}, declared)

	absent, err := LoadModuleResolutions(write(t, `name: platform
modules:
    - name: saas
      source: owner/saas
      version: "0.0.68"
`))
	require.NoError(t, err)
	require.Nil(t, absent, "a workspace that declares nothing must read as nothing declared")

	missing, err := LoadModuleResolutions(t.TempDir())
	require.NoError(t, err, "a workspace assembled in memory declares nothing, which is not an error")
	require.Nil(t, missing)

	_, err = LoadModuleResolutions(write(t, `name: platform
module-resolution:
    saas: worktree
modules:
    - name: saas
      source: owner/saas
`))
	require.ErrorContains(t, err, "saas", "an unsupported value must name the module it was declared for")
	require.ErrorContains(t, err, "worktree")

	// A top-level map can name a module that does not exist — a typo surface the
	// per-entry spelling did not have. Ignored, the declaration would resolve
	// nothing and the module would fail verified, somewhere else entirely.
	_, err = LoadModuleResolutions(write(t, `name: platform
module-resolution:
    sass: git
modules:
    - name: saas
      source: owner/saas
`))
	require.ErrorContains(t, err, "sass", "a declaration for an uncomposed module must be refused by name")

	// The per-entry spelling is what core silently drops on its next write to
	// this file, so it must never appear to work.
	_, err = LoadModuleResolutions(write(t, `name: platform
modules:
    - name: saas
      source: owner/saas
      resolution: git
`))
	require.ErrorContains(t, err, "saas")
	require.ErrorContains(t, err, ModuleResolutionKey, "the error must name the key that does survive a write")
}

// The reason the declaration is a top-level key and not a per-module one: core
// carries unknown top-level keys through a load-and-save on Workspace.Extensions
// and has no such map on ModuleReference. `codefly add module` saves the
// workspace, so a per-module key would be deleted from every *other* module in
// the file by an unrelated command, and the developer would commit that
// deletion. This is that round trip, through core itself.
func TestCommittedResolutionSurvivesAWorkspaceSave(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, resources.WorkspaceConfigurationName), []byte(`name: platform
layout: modules
module-resolution:
    saas: git
modules:
    - name: saas
      source: owner/saas
      version: "0.0.68"
`), 0o600))

	workspace, err := resources.LoadWorkspaceFromDir(ctx, dir)
	require.NoError(t, err)
	// What `codefly add module` does to the file when it composes another module.
	require.NoError(t, workspace.Save(ctx))

	declared, err := LoadModuleResolutions(dir)
	require.NoError(t, err)
	require.Equal(t, map[string]WorkspaceResolution{"saas": WorkspaceResolutionGit}, declared,
		"a declaration that does not survive a write to the file it lives in is not committed")
}

func TestResolutionRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()

	absent, err := LoadResolutionReceipts(dir)
	require.NoError(t, err, "an absent record is the normal case")
	require.Empty(t, absent)

	receipts := map[string]*ResolutionReceipt{
		"saas": {
			Source: "owner/saas", Requested: "v1.0.0", Mode: ResolutionModeVerified,
			Version: "1.0.0", Path: "/cache/saas/v1", Digest: "sha256:abc", Commit: "deadbeef",
		},
		"documents": {
			Source: "owner/documents", Module: "module", Requested: "latest",
			Mode: ResolutionModeGit, Version: "v2.0.0", Path: "/cache/documents/v2",
		},
	}
	require.NoError(t, SaveResolutionReceipts(context.Background(), dir, receipts))
	loaded, err := LoadResolutionReceipts(dir)
	require.NoError(t, err)
	require.Equal(t, receipts, loaded, "a receipt binds the whole request, not just the path")

	// Malformed is an error, never an empty set: read as empty it would resolve
	// an opted-out module through the verified package and report the failure as
	// missing module-trust, and would reclassify every machine path as a user
	// checkout.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ResolutionRecordName), []byte("resolved: [\n"), 0o600))
	_, err = LoadResolutionReceipts(dir)
	require.Error(t, err)
}

// A record written by a CLI that predates receipts still identifies its module
// as git-resolved and its path as machine output; it just cannot claim to answer
// any request until the module is re-materialized.
func TestLoadResolutionReceiptsMigratesGitResolvedRecord(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ResolutionRecordName),
		[]byte("git-resolved:\n    saas: /cache/saas/v0.0.1\n"), 0o600))

	receipts, err := LoadResolutionReceipts(dir)
	require.NoError(t, err)
	require.Equal(t, ResolutionModeGit, receipts["saas"].Mode)
	require.Equal(t, "/cache/saas/v0.0.1", receipts["saas"].Path)
	require.True(t, ResolutionModeFor(nil, nil, receipts["saas"], "").Unverified(), "the opt-out must survive the upgrade")

	ref := &resources.ModuleReference{Name: "saas", Source: "owner/saas", Version: "v0.0.1"}
	require.False(t, receipts["saas"].Answers(ref, ResolutionModeGit),
		"a migrated record records no request, so it answers none")
}

// A receipt is eligible only for the request it was produced for: any change to
// the source, module subpath, requested version or materialization mode makes it
// unable to vouch for its path.
func TestResolutionReceiptAnswers(t *testing.T) {
	ref := &resources.ModuleReference{Name: "saas", Source: "owner/saas", Module: "module", Version: "v0.0.1"}
	receipt := &ResolutionReceipt{
		Source: "owner/saas", Module: "module", Requested: "v0.0.1",
		Mode: ResolutionModeGit, Version: "v0.0.1", Path: "/cache/saas/v0.0.1",
	}
	require.True(t, receipt.Answers(ref, ResolutionModeGit))
	require.False(t, receipt.Answers(ref, ResolutionModeVerified), "mode is part of the request")

	bumped := *ref
	bumped.Version = "v9.9.9"
	require.False(t, receipt.Answers(&bumped, ResolutionModeGit), "a bumped version is a new request")

	moved := *ref
	moved.Source = "owner/other"
	require.False(t, receipt.Answers(&moved, ResolutionModeGit), "a changed source is a new request")

	subpath := *ref
	subpath.Module = "other"
	require.False(t, receipt.Answers(&subpath, ResolutionModeGit), "a changed module subpath is a new request")

	// A bare semver and its "v"-prefixed spelling resolve to the same artifact,
	// so editing the spelling must not invalidate a receipt that does answer the
	// request — it would report a stale materialization where none exists.
	bareSpelling := *ref
	bareSpelling.Version = "0.0.1"
	require.True(t, receipt.Answers(&bareSpelling, ResolutionModeGit),
		"v0.0.1 and 0.0.1 are the same request")

	// A constraint expression is not a version and must keep comparing verbatim.
	constrained := &resources.ModuleReference{Name: "saas", Source: "owner/saas", Version: ">=0.0.1"}
	constrainedReceipt := &ResolutionReceipt{
		Source: "owner/saas", Requested: ">=0.0.1", Mode: ResolutionModeGit,
		Version: "v0.0.9", Path: "/cache/saas/v0.0.9",
	}
	require.True(t, constrainedReceipt.Answers(constrained, ResolutionModeGit))
	require.False(t, constrainedReceipt.Answers(ref, ResolutionModeGit),
		"a constraint and an exact version are different requests")

	// An absent version and an explicit `latest` are the same request spelled
	// two ways, so switching between them must not invalidate the receipt.
	latest := &resources.ModuleReference{Name: "saas", Source: "owner/saas", Version: ""}
	latestReceipt := &ResolutionReceipt{
		Source: "owner/saas", Requested: "latest", Mode: ResolutionModeGit,
		Version: "v0.1.0", Path: "/cache/saas/v0.1.0",
	}
	require.True(t, latestReceipt.Answers(latest, ResolutionModeGit))
}

// An importing workspace inherits the imported workspace's declaration for the
// modules that workspace composes.
//
// Before this, a composition that imported another could neither inherit the
// policy nor restate it: restating is refused because those modules are not
// composed in the importer, so there was no legal way to say how an imported
// module resolves. The only mechanism left was a machine-local
// codefly.local.yaml, which a composition that renders a committed, deployed
// artifact cannot use (northwind/platform-northwind#104, codefly-dev/cli#906).
func TestLoadModuleResolutionsInheritsFromImportedWorkspace(t *testing.T) {
	root := t.TempDir()

	platform := filepath.Join(root, "platform-base")
	require.NoError(t, os.MkdirAll(platform, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(platform, resources.WorkspaceConfigurationName), []byte(`name: platform-base
module-resolution:
    saas: git
    documents: git
modules:
    - name: saas
      source: owner/saas
      version: "0.0.90"
    - name: documents
      source: owner/documents
      version: "0.0.28"
`), 0o600))

	product := filepath.Join(root, "product")
	require.NoError(t, os.MkdirAll(product, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(product, resources.WorkspaceConfigurationName), []byte(`name: product
workspaces:
    - name: platform-base
      path: ../platform-base
module-resolution:
    quill: git
modules:
    - name: quill
      source: owner/solutions
      version: "0.0.16"
`), 0o600))

	declared, err := LoadModuleResolutions(product)
	require.NoError(t, err)
	require.Equal(t, map[string]WorkspaceResolution{
		"quill":     WorkspaceResolutionGit,
		"saas":      WorkspaceResolutionGit,
		"documents": WorkspaceResolutionGit,
	}, declared, "the importer's own declaration plus the imported workspace's, for the modules each composes")

	// An import whose own workspace declares nothing adds nothing, and is not an
	// error: the importer's own declaration still stands.
	quiet := filepath.Join(root, "quiet")
	require.NoError(t, os.MkdirAll(quiet, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(quiet, resources.WorkspaceConfigurationName), []byte(`name: quiet
modules:
    - name: other
      source: owner/other
      version: "1.0.0"
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(product, resources.WorkspaceConfigurationName), []byte(`name: product
workspaces:
    - name: quiet
      path: ../quiet
module-resolution:
    quill: git
modules:
    - name: quill
      source: owner/solutions
      version: "0.0.16"
`), 0o600))
	only, err := LoadModuleResolutions(product)
	require.NoError(t, err)
	require.Equal(t, map[string]WorkspaceResolution{"quill": WorkspaceResolutionGit}, only)
}

// A cycle of imports terminates instead of recursing until the stack goes.
func TestLoadModuleResolutionsStopsOnAnImportCycle(t *testing.T) {
	root := t.TempDir()
	for _, pair := range [][2]string{{"a", "b"}, {"b", "a"}} {
		dir := filepath.Join(root, pair[0])
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, resources.WorkspaceConfigurationName), []byte(`name: `+pair[0]+`
workspaces:
    - name: `+pair[1]+`
      path: ../`+pair[1]+`
module-resolution:
    `+pair[0]+`-module: git
modules:
    - name: `+pair[0]+`-module
      source: owner/`+pair[0]+`
      version: "1.0.0"
`), 0o600))
	}
	declared, err := LoadModuleResolutions(filepath.Join(root, "a"))
	require.NoError(t, err)
	require.Equal(t, map[string]WorkspaceResolution{
		"a-module": WorkspaceResolutionGit,
		"b-module": WorkspaceResolutionGit,
	}, declared)
}

// A released import is resolved, not skipped.
//
// The first version of this inheritance (#907) handled `path:` imports only and
// skipped a reference carrying source + version, on the grounds that there was
// "nothing on disk to read". That left a consumer unable to drop the `path:`
// stopgap: the moment the import named a release, its module-resolution stopped
// being inherited and the render landed back on "module <x> is pinned but
// workspace declares no module-trust".
func TestLoadModuleResolutionsResolvesAReleasedImport(t *testing.T) {
	root := t.TempDir()
	product := filepath.Join(root, "product")
	require.NoError(t, os.MkdirAll(product, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(product, resources.WorkspaceConfigurationName), []byte(`name: product
workspaces:
    - name: platform-base
      source: owner/platform-base
      version: "0.0.1"
module-resolution:
    quill: git
modules:
    - name: quill
      source: owner/solutions
      version: "0.0.16"
`), 0o600))

	// No resolver can reach a registry here, so the released import must FAIL
	// loudly naming the workspace -- not be silently skipped, which is what
	// produced the bug this test exists for.
	_, err := LoadModuleResolutions(product)
	require.Error(t, err, "a released import that cannot be resolved must say so, not read as nothing declared")
	require.Contains(t, err.Error(), "platform-base")
}

// The probe carries what a released import declares, so the resolver has
// something to resolve from.
func TestWorkspaceProbeCarriesAReleasedImportsCoordinates(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, resources.WorkspaceConfigurationName), []byte(`name: product
workspaces:
    - name: platform-base
      source: owner/platform-base
      version: "0.0.1"
      workspace: sub
`), 0o600))
	probe, err := loadWorkspaceProbe(dir)
	require.NoError(t, err)
	require.Len(t, probe.Workspaces, 1)
	require.Equal(t, "owner/platform-base", probe.Workspaces[0].Source)
	require.Equal(t, "0.0.1", probe.Workspaces[0].Version)
	require.Equal(t, "sub", probe.Workspaces[0].Workspace)
}

func sharedReleaseWorkspace(t *testing.T) (string, *pinnedfixture.Fixture) {
	t.Helper()
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	f := pinnedfixture.New(t)
	f.UseGitHub(t)
	dir := t.TempDir()
	pinnedfixture.AllowTempDirCleanup(t, dir)
	doc := fmt.Sprintf(`name: shared
layout: modules
module-trust:
  repositories:
    codefly/billing: %[1]s
    codefly/ledger: %[1]s
  asset-prefixes:
    codefly/billing: billing
    codefly/ledger: entries
  signers:
    codefly/billing:
      %[2]s: %[3]q
    codefly/ledger:
      %[2]s: %[3]q
modules:
  - name: billing
    package: codefly/billing
  - name: ledger
    package: codefly/ledger
`, pinnedfixture.RepositoryURL(), pinnedfixture.Signer, f.SignerKeyBase64())
	path := filepath.Join(dir, resources.WorkspaceConfigurationName)
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
	return dir, f
}

func TestSharedReleaseAssets(t *testing.T) {
	dir, f := sharedReleaseWorkspace(t)
	f.AddPackage(t, "v0.1.0", "0.1.0", pinnedfixture.Commit, "codefly/billing", "billing-", "invoices")
	f.AddPackage(t, "v0.1.0", "0.1.0", pinnedfixture.Commit, "codefly/ledger", "entries-", "transactions")
	f.AddPrefixedRelease(t, "0.1.1", pinnedfixture.Commit, "unrelated")
	for _, tc := range []struct{ name, content string }{{"billing", "invoices"}, {"ledger", "transactions"}} {
		ref := &resources.ModuleReference{Name: tc.name, Source: pinnedfixture.Owner + "/" + pinnedfixture.RepoName, Version: "0.1.0"}
		got, err := ResolvePinnedModule(t.Context(), dir, ref)
		require.NoError(t, err)
		require.Equal(t, "codefly/"+tc.name, got.Package)
		require.Equal(t, pinnedfixture.Commit, got.Commit)
		body, err := os.ReadFile(filepath.Join(got.Dir, "services", "frontend.txt"))
		require.NoError(t, err)
		require.Equal(t, tc.content, string(body))
		ref.Version = ">=0.1.0"
		latest, err := ResolvePinnedModule(t.Context(), dir, ref)
		require.NoError(t, err)
		require.Equal(t, got, latest)
	}
}

func TestSharedReleaseSelection(t *testing.T) {
	dir, _ := sharedReleaseWorkspace(t)
	session, err := NewSelectionSession(dir, t.TempDir(), "shared")
	require.NoError(t, err)
	resolver := session.Engine.Resolver.(*corecomposition.GitHubResolver)
	pkg := resolver.Packages["codefly/ledger"]
	require.Equal(t, "entries-module.tar", pkg.ArtifactAsset)
	require.Equal(t, "entries-module.package.codefly.yaml", pkg.MetadataAsset)
	require.Equal(t, "entries-provenance.json", pkg.ProvenanceAsset)
	require.Equal(t, "entries-provenance.sig", pkg.SignatureAsset)
}

func TestSharedReleaseRejectsWrongPackage(t *testing.T) {
	dir, f := sharedReleaseWorkspace(t)
	f.AddPackage(t, "v0.1.0", "0.1.0", pinnedfixture.Commit, "codefly/billing", "entries-", "wrong")
	_, err := ResolvePinnedModule(t.Context(), dir, &resources.ModuleReference{Name: "ledger", Source: pinnedfixture.RepositoryURL(), Version: "0.1.0"})
	require.ErrorIs(t, err, corecomposition.ErrPackageIdentity)
}

func TestSharedReleaseRejectsInvalidPrefixes(t *testing.T) {
	dir, _ := sharedReleaseWorkspace(t)
	path := filepath.Join(dir, resources.WorkspaceConfigurationName)
	doc, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, bad := range []string{"codefly/ledger: ../entries", "codefly/ledger: BILLING", "codefly/unknown: other", "codefly/ledger: ''"} {
		updated := strings.Replace(string(doc), "codefly/ledger: entries", bad, 1)
		require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))
		_, _, err := LoadModuleTrust(dir)
		require.ErrorContains(t, err, "module-trust.asset-prefixes", bad)
	}
}
