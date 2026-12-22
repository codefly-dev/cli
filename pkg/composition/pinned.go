package composition

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/codefly-dev/core/localsource"

	"github.com/Masterminds/semver"
	"github.com/codefly-dev/cli/pkg/gh"
	corecomposition "github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/discovery"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/shared"
	"github.com/google/go-github/v89/github"
	"gopkg.in/yaml.v3"
)

// cacheMarkerFileName is the marker composition.Materializer writes into every
// materialized directory (core composition/materialize.go's cacheMarkerName,
// unexported there). It must be excluded when recomputing a cached tree's
// canonical digest, exactly as core's own verifyCache does internally.
const cacheMarkerFileName = ".codefly-cache.json"

// resolvedIndexName records, globally (not per workspace — see
// resolvedIndexRoot), the digest and peeled commit a (package, exact version)
// pair last verified to. It lets a concrete pin re-resolve to its cached,
// already-verified directory without a network round trip, and lets a moved
// tag be caught even the first time a *different* workspace or worktree
// resolves that same package version.
const resolvedIndexName = ".codefly-resolved-versions.json"

// resolvedEntry is one entry of the on-disk resolved-version index.
type resolvedEntry struct {
	Digest string `json:"digest"`
	Commit string `json:"commit"`
}

// PinnedResolution is what a pinned module resolved to: the materialized
// module directory plus the facts a `module.codefly.lock`-shaped overlay
// record (and `codefly doctor workspace`) can report.
type PinnedResolution struct {
	Dir     string
	Package string
	Version string
	Digest  string
	Commit  string
}

// ResolvePinnedModule resolves ref (a `source@version` module reference) to a
// verified, materialized module directory: it identifies the trusted GitHub
// package the reference names, fetches (or reuses a cached) module-package
// release, verifies its signature and digest against the workspace's
// `module-trust` policy, and extracts it into the workspace's
// content-addressed module cache. It fails closed — any resolution, network,
// or verification error is returned rather than falling back silently.
func ResolvePinnedModule(ctx context.Context, workspaceDir string, ref *resources.ModuleReference) (*PinnedResolution, error) {
	if err := requirePublishedSources(ctx, "verified package resolution"); err != nil {
		return nil, err
	}
	if commit, ok := CommitPin(ref.Version); ok {
		// Said by name rather than as "not a valid semantic version": the pin is
		// well-formed, it just names something no package is published for.
		return nil, fmt.Errorf("module <%s> pins commit %s: no module package is published at a commit, so it cannot be verified; a commit pin is for validation and resolves by git clone — release from a tag", ref.Name, commit)
	}
	trust, packageID, pkg, err := loadTrustAndIdentity(workspaceDir, ref)
	if err != nil {
		return nil, err
	}
	materializer, err := newModuleMaterializer(workspaceDir)
	if err != nil {
		return nil, err
	}
	indexRoot := resolvedIndexRoot()

	if exactVersion, ok := exactPinnedVersion(ref.Version); ok {
		if entry, ok := readResolvedIndex(indexRoot, packageID, exactVersion); ok {
			if dir, cacheErr := cachedPackageDir(materializer, packageID, exactVersion, entry.Digest); cacheErr == nil {
				moduleDir, moduleErr := moduleSubdir(dir, ref.Module)
				if moduleErr != nil {
					return nil, moduleErr
				}
				return &PinnedResolution{
					Dir: moduleDir, Package: packageID, Version: exactVersion,
					Digest: entry.Digest, Commit: entry.Commit,
				}, nil
			}
		}
	}

	client, err := gh.NewClient()
	if err != nil {
		return nil, fmt.Errorf("configure GitHub client: %w", err)
	}
	version, err := resolvePackageVersion(ctx, client, pkg.Owner, pkg.RepositoryName, pkg.ArtifactAsset, ref.Version)
	if err != nil {
		return nil, err
	}
	resolver := corecomposition.NewGitHubResolver(client, nil, map[string]corecomposition.GitHubPackage{packageID: pkg})
	release, err := fetchPackageRelease(ctx, resolver, packageID, &pkg, version)
	if err != nil {
		return nil, err
	}
	verified, err := corecomposition.VerifyRelease(release, packageID, version, trust)
	if err != nil {
		return nil, err
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(release.Artifact))
	if previous, ok := readResolvedIndex(indexRoot, packageID, version); ok &&
		(previous.Digest != digest || previous.Commit != release.Commit) {
		return nil, fmt.Errorf("%w: %s@%s previously resolved to commit %s, now %s", corecomposition.ErrMovedTag, packageID, version, previous.Commit, release.Commit)
	}
	cacheDir, err := materializer.Materialize(ctx, verified)
	if err != nil {
		return nil, err
	}
	// Record the verified digest/commit before checking ref.Module: the
	// package itself verified and materialized successfully regardless of
	// whether this particular reference's module subpath exists in it, so a
	// second call (even with the same bad ref.Module) should hit the
	// no-network cache path rather than re-fetching from GitHub every time.
	if indexErr := writeResolvedIndex(ctx, indexRoot, packageID, version, resolvedEntry{Digest: digest, Commit: release.Commit}); indexErr != nil {
		return nil, indexErr
	}
	moduleDir, err := moduleSubdir(cacheDir, ref.Module)
	if err != nil {
		return nil, err
	}
	return &PinnedResolution{
		Dir: moduleDir, Package: packageID, Version: version,
		Digest: digest, Commit: release.Commit,
	}, nil
}

// CheckModuleTrustCoverage reports, without any network access, whether ref's
// pinned module resolves to a trusted package identity: a workspace with no
// `module-trust` at all, or one whose `module-trust` doesn't cover ref's
// repository, both error exactly as ResolvePinnedModule would fail later —
// letting `codefly doctor workspace` catch either case before a run is
// attempted, for every pinned module individually rather than only checking
// that *some* module-trust block exists.
func CheckModuleTrustCoverage(workspaceDir string, ref *resources.ModuleReference) error {
	_, _, _, err := loadTrustAndIdentity(workspaceDir, ref)
	return err
}

// loadTrustAndIdentity loads the workspace's module-trust policy and resolves
// ref's trusted GitHub package identity against it — the shared, network-free
// prefix of ResolvePinnedModule and CheckModuleTrustCoverage.
func loadTrustAndIdentity(workspaceDir string, ref *resources.ModuleReference) (corecomposition.TrustPolicy, string, corecomposition.GitHubPackage, error) {
	trust, names, err := loadModuleTrust(workspaceDir)
	if err != nil {
		return corecomposition.TrustPolicy{}, "", corecomposition.GitHubPackage{}, err
	}
	if trust == nil {
		return corecomposition.TrustPolicy{}, "", corecomposition.GitHubPackage{}, fmt.Errorf("module %s is pinned but workspace declares no module-trust; add the package's repository and signer, or set resolve.%s.git: true in codefly.local.yaml to use the unverified git clone", ref.Name, ref.Name)
	}
	packageID, pkg, err := resolvePackageIdentity(ref, *trust, names)
	if err != nil {
		return corecomposition.TrustPolicy{}, "", corecomposition.GitHubPackage{}, err
	}
	return *trust, packageID, pkg, nil
}

// resolvedIndexRoot is deliberately global (not workspace-scoped, unlike the
// materializer's own cache) so a moved tag already caught by one workspace or
// git worktree is remembered when a *different* one resolves the same
// package version for the first time, instead of trusting it fresh.
// newModuleMaterializer builds the core Materializer with its cache root taken
// from the same function the rest of the CLI asks, so a configured
// ModuleCacheEnv moves the verified packages and the paths pinnedManaged
// recognizes as CLI-managed together. Going through NewMaterializer keeps core's
// archive limits rather than restating them here.
func newModuleMaterializer(workspaceDir string) (*corecomposition.Materializer, error) {
	root, err := verifiedPinnedModuleCacheRoot(workspaceDir)
	if err != nil {
		return nil, err
	}
	materializer := corecomposition.NewMaterializer(workspaceDir)
	materializer.Root = root
	return materializer, nil
}

// resolvedIndexRoot stays under CODEFLY_HOME even when ModuleCacheEnv moves the
// cache: it is not cache content but the machine's memory of which commit a
// (package, version) pair verified to, and keeping it in one place is what lets
// a moved tag caught under one cache root still be caught under another.
func resolvedIndexRoot() string {
	return filepath.Join(resources.CodeflyHomeDir(), "modules")
}

// moduleSubdir joins module onto dir and confirms the result is populated,
// mirroring the git-clone fallback's check: a materialized package whose
// `module:` field names a subpath that does not exist is a configuration
// error to surface immediately, not a transient cache miss a network retry
// would fix.
func moduleSubdir(dir, module string) (string, error) {
	target := dir
	if module != "" {
		target = filepath.Join(dir, filepath.FromSlash(module))
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) == 0 {
		return "", fmt.Errorf("materialized module package at %s but module subpath %q is missing", dir, module)
	}
	return target, nil
}

func exactPinnedVersion(version string) (string, bool) {
	version = strings.TrimSpace(version)
	if version == "" || version == latestVersion {
		return "", false
	}
	parsed, err := semver.NewVersion(strings.TrimPrefix(version, "v"))
	if err != nil {
		return "", false
	}
	return parsed.String(), true
}

// cachedPackageDir returns digest's cache directory for a no-network fast
// path, but only after confirming both its manifest identity and its
// canonical tree digest still match what was recorded when it was verified —
// a manifest-only check would let a directory tampered with (or corrupted)
// after materialization be trusted silently forever, defeating the point of
// verifying it in the first place.
func cachedPackageDir(materializer *corecomposition.Materializer, packageID, version, digest string) (string, error) {
	path, err := materializer.CachePath(digest)
	if err != nil {
		return "", err
	}
	manifest, err := corecomposition.LoadPackageManifest(path)
	if err != nil {
		return "", err
	}
	if manifest.ID != packageID || manifest.Version != version {
		return "", fmt.Errorf("cached module package at %s identifies %s@%s, want %s@%s", path, manifest.ID, manifest.Version, packageID, version)
	}
	if err := verifyCachedTreeDigest(path, digest); err != nil {
		return "", err
	}
	return path, nil
}

// verifyCachedTreeDigest recomputes path's canonical archive digest (see
// core composition.CanonicalArchive) excluding the cache marker file, the
// same computation core's Materializer performs internally on every cache
// hit, and rejects a mismatch. CanonicalArchive itself has no exclusion knob,
// so the tree is copied minus the marker into a scratch directory first.
func verifyCachedTreeDigest(path, expectedDigest string) error {
	scratch, err := os.MkdirTemp("", "codefly-verify-cache-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	if copyErr := copyTreeExcluding(path, scratch, cacheMarkerFileName); copyErr != nil {
		return copyErr
	}
	_, digest, err := corecomposition.CanonicalArchive(scratch)
	if err != nil {
		return err
	}
	if digest != expectedDigest {
		return fmt.Errorf("%w: cached module package at %s has digest %s, want %s", corecomposition.ErrDigestMismatch, path, digest, expectedDigest)
	}
	return nil
}

// copyTreeExcluding copies src into dst, skipping excludeName. Both reads and
// writes go through an os.Root scoped to src/dst respectively, rather than
// plain os.ReadFile/os.WriteFile on a filepath.Join'd path, so a symlink
// swapped in between WalkDir's directory listing and the read cannot redirect
// either side outside its own tree.
func copyTreeExcluding(src, dst, excludeName string) error {
	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	if mkdirErr := os.MkdirAll(dst, 0o755); mkdirErr != nil {
		return mkdirErr
	}
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	return filepath.WalkDir(src, func(current string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, relErr := filepath.Rel(src, current)
		if relErr != nil {
			return relErr
		}
		if relative == "." {
			return nil
		}
		if relative == excludeName {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return dstRoot.MkdirAll(relative, 0o755)
		}
		info, err := srcRoot.Lstat(relative)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cached module package tree contains a symlink at %s", relative)
		}
		data, err := srcRoot.ReadFile(relative)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o755
		}
		return dstRoot.WriteFile(relative, data, mode)
	})
}

func readResolvedIndex(root, packageID, version string) (resolvedEntry, bool) {
	data, err := os.ReadFile(filepath.Join(root, resolvedIndexName))
	if err != nil {
		return resolvedEntry{}, false
	}
	var index map[string]resolvedEntry
	if err := json.Unmarshal(data, &index); err != nil {
		return resolvedEntry{}, false
	}
	entry, ok := index[packageID+"@"+version]
	return entry, ok
}

// writeResolvedIndex serializes its read-modify-write of the shared index
// file with a cross-process lock and writes atomically: two concurrent
// resolutions (different packages, different `codefly run` processes) each
// doing a naive read-whole-map/set-one-key/write-whole-map cycle would
// otherwise silently lose whichever one wrote last, and a crash mid-write
// would otherwise leave the file truncated — either failure mode silently
// disables moved-tag detection for the lost entries instead of failing loud.
func writeResolvedIndex(ctx context.Context, root, packageID, version string, entry resolvedEntry) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	path := filepath.Join(root, resolvedIndexName)
	return WithFileLock(path+".lock", 30*time.Second, func() error {
		index := map[string]resolvedEntry{}
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &index)
		}
		index[packageID+"@"+version] = entry
		data, err := json.MarshalIndent(index, "", "  ")
		if err != nil {
			return err
		}
		return shared.WriteFileAtomic(ctx, path, data, 0o600)
	})
}

// resolvePackageIdentity maps ref's committed source to the module-trust
// package ID it corresponds to. A reference names a repository (via Source),
// not a package ID directly, so the ID is found by reverse lookup on
// `module-trust.repositories`; when several packages share a repository, the
// workspace must disambiguate with a `package:` field on the module (read
// from the raw workspace document, since core's ModuleReference does not
// carry it yet).
func resolvePackageIdentity(ref *resources.ModuleReference, trust corecomposition.TrustPolicy, names packageNames) (string, corecomposition.GitHubPackage, error) {
	packageOverride := names.overrides[ref.Name]
	target := normalizeRepositoryURL(PinnedSourceURL(ref.Source))
	var matches []string
	for id, repository := range trust.Repositories {
		if normalizeRepositoryURL(repository) == target {
			matches = append(matches, id)
		}
	}
	var packageID string
	switch {
	case packageOverride != "":
		if !slices.Contains(matches, packageOverride) {
			return "", corecomposition.GitHubPackage{}, fmt.Errorf("module %s: package %q is not declared under module-trust.repositories for %s", ref.Name, packageOverride, target)
		}
		packageID = packageOverride
	case len(matches) == 1:
		packageID = matches[0]
	case len(matches) == 0:
		return "", corecomposition.GitHubPackage{}, fmt.Errorf("module %s: no module-trust.repositories entry matches %s; add its repository and signer to workspace.codefly.yaml", ref.Name, target)
	default:
		sort.Strings(matches)
		return "", corecomposition.GitHubPackage{}, fmt.Errorf("module %s: repository %s matches multiple trusted packages (%s); set package: on the module reference to disambiguate", ref.Name, target, strings.Join(matches, ", "))
	}
	pkg, err := githubPackage(trust.Repositories[packageID], names.prefixes[packageID])
	return packageID, pkg, err
}

// Both pinned modules and product selections must fetch the same signed assets.
func githubPackage(repository, prefix string) (corecomposition.GitHubPackage, error) {
	owner, repo, err := splitGitHubRepository(repository)
	if err != nil {
		return corecomposition.GitHubPackage{}, err
	}
	if prefix != "" {
		prefix += "-"
	}
	return corecomposition.GitHubPackage{
		Owner: owner, RepositoryName: repo, RepositoryURL: repository,
		ArtifactAsset: prefix + moduleArchiveName, MetadataAsset: prefix + corecomposition.PackageManifestFileName,
		ProvenanceAsset: prefix + "provenance.json", SignatureAsset: prefix + "provenance.sig",
	}, nil
}

// PinnedSourceURL turns a committed source identity into a clonable/parsable
// GitHub URL. A bare "owner/repo" slug (how `add module` records identity)
// becomes a GitHub HTTPS URL; a source that is already a URL is used verbatim.
func PinnedSourceURL(source string) string {
	if strings.Contains(source, "://") || strings.Contains(source, "@") {
		return source
	}
	return "https://github.com/" + source + ".git"
}

func normalizeRepositoryURL(raw string) string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(raw), "/"), ".git")
}

func splitGitHubRepository(repositoryURL string) (string, string, error) {
	parsed, err := url.Parse(normalizeRepositoryURL(repositoryURL))
	if err != nil || parsed.Host == "" {
		return "", "", fmt.Errorf("module-trust repository %q is not a valid GitHub URL", repositoryURL)
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("module-trust repository %q must be https://github.com/<owner>/<repo>", repositoryURL)
	}
	return parts[0], parts[1], nil
}

// modulePackageTagPrefix is a second, literal tag convention some producers
// publish module-package releases under (distinguishing the track from the
// deploy-counter releases sharing the plain "v*" namespace by tag name rather
// than by asset presence). GitHubResolver.Resolve can only ever fetch a plain
// "v"+version tag, so a release found only under this prefix is fetched via
// fetchPackageRelease's Fetch fallback instead.
const modulePackageTagPrefix = "module-package/v"
const moduleArchiveName = "module.tar"

// resolvePackageVersion maps ref.Version to an exact module-package release
// version. An exact version is used as-is; "latest" or a semver constraint
// lists releases and picks the highest one satisfying it, recognizing a
// candidate under either tag convention a producer might publish: a literal
// "module-package/v"+version tag, or a plain "v"+version tag that also
// carries the module-package release assets (module.tar/provenance.json/
// provenance.sig) — a plain "v"+version tag without those assets is a
// deploy-counter release on the same tag namespace and is never a candidate.
func resolvePackageVersion(ctx context.Context, client *github.Client, owner, repo, artifactAsset, versionSpec string) (string, error) {
	if version, ok := exactPinnedVersion(versionSpec); ok {
		return version, nil
	}
	versionSpec = strings.TrimSpace(versionSpec)
	var constraint *semver.Constraints
	if versionSpec != "" && versionSpec != latestVersion {
		var err error
		constraint, err = semver.NewConstraint(versionSpec)
		if err != nil {
			return "", fmt.Errorf("module package version %q is not a valid semantic version or constraint: %w", versionSpec, err)
		}
	}
	return highestPackageVersion(ctx, client, owner, repo, artifactAsset, constraint, versionSpec)
}

func highestPackageVersion(ctx context.Context, client *github.Client, owner, repo, artifactAsset string, constraint *semver.Constraints, label string) (string, error) {
	opts := &github.ListOptions{PerPage: 100}
	var versions []*semver.Version
	for {
		releases, resp, err := client.Repositories.ListReleases(ctx, owner, repo, opts)
		if err != nil {
			return "", fmt.Errorf("list releases of %s/%s: %w", owner, repo, err)
		}
		for _, release := range releases {
			tag := release.GetTagName()
			var versionText string
			// A shared tag can contain only another package's assets. Keep
			// tag-only discovery for legacy module-package releases.
			hasArchive := hasReleaseAsset(release.Assets, artifactAsset)
			switch {
			case strings.HasPrefix(tag, modulePackageTagPrefix) && (artifactAsset == moduleArchiveName || hasArchive):
				versionText = strings.TrimPrefix(tag, modulePackageTagPrefix)
			case strings.HasPrefix(tag, "v") && hasArchive:
				versionText = strings.TrimPrefix(tag, "v")
			default:
				continue
			}
			version, err := semver.NewVersion(versionText)
			if err != nil {
				continue
			}
			if constraint != nil && !constraint.Check(version) {
				continue
			}
			versions = append(versions, version)
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	if len(versions) == 0 {
		if constraint != nil {
			return "", fmt.Errorf("no module-package release on %s/%s satisfies %q", owner, repo, label)
		}
		return "", fmt.Errorf("no module-package releases published on %s/%s", owner, repo)
	}
	sort.Sort(semver.Collection(versions))
	return versions[len(versions)-1].String(), nil
}

func hasReleaseAsset(assets []*github.ReleaseAsset, name string) bool {
	for _, asset := range assets {
		if asset.GetName() == name {
			return true
		}
	}
	return false
}

// fetchPackageRelease fetches version's release, trying both tag conventions
// GitHubResolver supports fetching: resolver.Resolve first (a plain
// "v"+version tag, the only one it can construct itself), then — because
// Resolve cannot address any other tag shape — resolver.Fetch with a
// structurally-valid placeholder Lock whose Source.Ref names the literal
// "module-package/v"+version tag verbatim (Fetch is the one exported method
// that takes an arbitrary ref rather than synthesizing one). Only Resolve's
// error is surfaced if both fail, since it names the more common convention.
func fetchPackageRelease(ctx context.Context, resolver *corecomposition.GitHubResolver, packageID string, pkg *corecomposition.GitHubPackage, version string) (*corecomposition.Release, error) {
	release, err := resolver.Resolve(ctx, corecomposition.ResolveRequest{Package: packageID, Version: version})
	if err == nil {
		return release, nil
	}
	prefixedTag := modulePackageTagPrefix + version
	fetched, fetchErr := resolver.Fetch(ctx, placeholderTagLock(packageID, pkg.RepositoryURL, version, prefixedTag))
	if fetchErr != nil {
		return nil, err
	}
	return fetched, nil
}

// placeholderTagLock builds a structurally-valid but otherwise-unused Lock
// purely to carry (repository, ref) through GitHubResolver.Fetch. Its
// Contracts/CompositionDigest/Commit fields exist only to satisfy
// Lock.Validate()'s format checks — Fetch never inspects their values, and
// VerifyRelease (not VerifyLockedRelease) is what actually authenticates the
// resulting release.
func placeholderTagLock(packageID, repositoryURL, version, ref string) *corecomposition.Lock {
	zeroDigest := "sha256:" + strings.Repeat("0", 64)
	return &corecomposition.Lock{
		Schema:  corecomposition.LockSchema,
		Module:  packageID,
		Package: packageID,
		Version: version,
		Source:  corecomposition.SourceLock{Repository: repositoryURL, Ref: ref, Commit: strings.Repeat("0", 40)},
		Artifact: corecomposition.ArtifactLock{
			MediaType: corecomposition.ArtifactMediaType,
			Digest:    zeroDigest,
			Signature: "placeholder",
		},
		Contracts:         map[string]string{corecomposition.ContractComposition: "1.0.0"},
		CompositionDigest: zeroDigest,
	}
}

// rawModuleTrust mirrors the `module-trust` block documented for
// workspace.codefly.yaml. It is side-parsed from the raw document rather than
// resources.Workspace because core's schema does not carry it yet (tracked
// separately as a small core change); this keeps the CLI-only until then.
type rawModuleTrust struct {
	AssetPrefixes map[string]string            `yaml:"asset-prefixes"`
	Repositories  map[string]string            `yaml:"repositories"`
	Signers       map[string]map[string]string `yaml:"signers"`
	BuildSigners  map[string]map[string]string `yaml:"build-signers"`
}

type rawWorkspaceModuleTrustProbe struct {
	ModuleTrust      *rawModuleTrust   `yaml:"module-trust"`
	ModuleResolution map[string]string `yaml:"module-resolution"`
	Modules          []struct {
		Name    string `yaml:"name"`
		Package string `yaml:"package"`
		// Resolution catches the per-module spelling of the declaration so it can
		// be refused rather than ignored. It is *not* where the declaration lives:
		// see LoadModuleResolutions.
		Resolution string `yaml:"resolution"`
	} `yaml:"modules"`
	// Workspaces are the workspaces this one imports. Their modules are composed
	// here, so their module-resolution declarations apply here too: see
	// LoadModuleResolutions.
	Workspaces []struct {
		Name string `yaml:"name"`
		Path string `yaml:"path"`
		// A released import carries no path: these are what it is resolved from.
		Source    string `yaml:"source"`
		Version   string `yaml:"version"`
		Workspace string `yaml:"workspace"`
	} `yaml:"workspaces"`
}

// loadWorkspaceProbe reads workspace.codefly.yaml and side-parses the keys core
// does not carry. It returns (nil, nil) when the file does not exist — a
// workspace assembled in memory (or one being created) declares none of them,
// which is not an error.
func loadWorkspaceProbe(workspaceDir string) (*rawWorkspaceModuleTrustProbe, error) {
	data, err := readSelectionMetadata(context.Background(), filepath.Join(workspaceDir, resources.WorkspaceConfigurationName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", resources.WorkspaceConfigurationName, err)
	}
	var probe rawWorkspaceModuleTrustProbe
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("parse %s: %w", resources.WorkspaceConfigurationName, err)
	}
	return &probe, nil
}

// WorkspaceResolution is a module's committed `module-resolution` value: how the
// workspace itself — not a machine-local overlay — says that module is to be
// resolved. An absent value is the empty string and means today's default, the
// producer's verified module package.
type WorkspaceResolution string

// WorkspaceResolutionGit is the one value a module may declare today:
// resolve `source` at `version` by cloning its git tag, unverified by
// declaration. It exists because most producers publish no signed module
// package yet, and a workspace must be able to say so in committed config —
// otherwise every machine needs the same `codefly.local.yaml` opt-out written
// by hand, which is exactly the per-machine step committed identity removes.
const WorkspaceResolutionGit WorkspaceResolution = "git"

// ModuleResolutionKey is the top-level workspace key holding the committed
// resolution declarations, as a map of module name to resolution.
//
// It is top level, and not a `resolution:` key on the module entry itself,
// because of how core round-trips this file. Core's Workspace carries an inline
// `Extensions` map, so a top-level key it does not know is preserved across a
// load-and-save — that is why `module-trust` survives one. Core's
// ModuleReference has no such map, so a key inside a module entry is dropped on
// read *and* never re-emitted on write: `codefly add module` (cmd/add/module.go,
// which calls workspace.Save) would silently delete the declaration from every
// other module in the file, and the developer would commit that deletion as part
// of an unrelated change. A declaration that survives only until the next write
// to the file it lives in is not a committed declaration.
const ModuleResolutionKey = "module-resolution"

// LoadModuleResolutions side-parses workspace.codefly.yaml for its
// `module-resolution` block, the way LoadModuleTrust side-parses `module-trust`.
// It returns (nil, nil) when the workspace declares none — the common case — so
// a caller can index the result without checking.
//
// Three things are errors naming the module rather than silently ignored keys,
// because the whole point of the declaration is to change how that module is
// resolved, and any of them falling through to verified resolution would be read
// as "the producer publishes a package" and fail much later, somewhere else:
// a value other than `git`; a name no composed module answers to (the typo
// surface a top-level map has and a per-entry key does not); and the per-entry
// `resolution:` spelling, which core silently drops on its next write to the
// file and which therefore must never appear to work.
func LoadModuleResolutions(workspaceDir string) (map[string]WorkspaceResolution, error) {
	return LoadModuleResolutionsContext(context.Background(), workspaceDir)
}

// LoadModuleResolutionsContext is LoadModuleResolutions with a context, which a
// released import needs: resolving one pulls an artifact, and a caller that can
// be cancelled should be.
func LoadModuleResolutionsContext(ctx context.Context, workspaceDir string) (map[string]WorkspaceResolution, error) {
	return loadModuleResolutions(ctx, workspaceDir, map[string]bool{})
}

// loadModuleResolutions is LoadModuleResolutions plus the set of workspace
// directories already visited, so a cycle of imports terminates instead of
// recursing until the stack goes.
func loadModuleResolutions(ctx context.Context, workspaceDir string, seen map[string]bool) (map[string]WorkspaceResolution, error) {
	key, err := filepath.Abs(workspaceDir)
	if err != nil {
		key = workspaceDir
	}
	if seen[key] {
		return nil, nil
	}
	seen[key] = true

	probe, err := loadWorkspaceProbe(workspaceDir)
	if err != nil || probe == nil {
		return nil, err
	}
	for _, module := range probe.Modules {
		if strings.TrimSpace(module.Resolution) == "" {
			continue
		}
		return nil, fmt.Errorf("module %q declares resolution: %q on its entry in %s; declare it as %s.%s instead — core does not preserve a per-module key and would drop it on the next write to this file",
			module.Name, module.Resolution, resources.WorkspaceConfigurationName, ModuleResolutionKey, module.Name)
	}
	// An imported workspace's declaration applies to the modules IT composes.
	// Without this a workspace that imports another can neither inherit the
	// policy nor restate it -- restating is refused below, because those modules
	// are not composed here -- so there is no legal way to say how an imported
	// module resolves, and the only mechanism left is a machine-local
	// codefly.local.yaml, which cannot be committed by a composition that
	// renders a deployed artifact.
	resolutions := map[string]WorkspaceResolution{}
	for _, imported := range probe.Workspaces {
		path := strings.TrimSpace(imported.Path)
		if path == "" {
			// Imported by release. It still has a module-resolution block; it
			// just is not on disk until the artifact is pulled. Resolving it
			// here is what lets a consumer drop the `path:` stopgap -- without
			// it, a released import inherits nothing and lands back on the
			// error this inheritance exists to remove.
			resolved, err := ResolveWorkspaceReference(ctx, &resources.WorkspaceReference{
				Name:      imported.Name,
				Source:    imported.Source,
				Version:   imported.Version,
				Workspace: imported.Workspace,
			})
			if err != nil {
				return nil, fmt.Errorf("imported workspace %q: %w", imported.Name, err)
			}
			path = resolved
		} else if !filepath.IsAbs(path) {
			path = filepath.Join(workspaceDir, path)
		}
		inherited, err := loadModuleResolutions(ctx, path, seen)
		if err != nil {
			return nil, fmt.Errorf("imported workspace %q: %w", imported.Name, err)
		}
		for name, value := range inherited {
			resolutions[name] = value
		}
	}

	if len(probe.ModuleResolution) == 0 {
		if len(resolutions) == 0 {
			return nil, nil
		}
		return resolutions, nil
	}
	composed := make(map[string]bool, len(probe.Modules))
	for _, module := range probe.Modules {
		composed[module.Name] = true
	}
	for name, value := range probe.ModuleResolution {
		declared := strings.TrimSpace(value)
		if declared == "" {
			continue
		}
		if WorkspaceResolution(declared) != WorkspaceResolutionGit {
			return nil, fmt.Errorf("%s declares %s: %q for module %q in %s; the only supported value is %q",
				ModuleResolutionKey, name, value, name, resources.WorkspaceConfigurationName, WorkspaceResolutionGit)
		}
		if !composed[name] {
			return nil, fmt.Errorf("%s declares %q in %s, but no module by that name is composed; the declaration would resolve nothing",
				ModuleResolutionKey, name, resources.WorkspaceConfigurationName)
		}
		resolutions[name] = WorkspaceResolutionGit
	}
	if len(resolutions) == 0 {
		return nil, nil
	}
	return resolutions, nil
}

// LoadModuleTrust side-parses workspace.codefly.yaml for its `module-trust`
// block and any per-module `package:` disambiguation. It returns (nil, _, nil)
// when the workspace declares no module-trust at all. Repository URLs are
// normalized (trailing "/" and ".git" stripped) so a workspace author's
// spelling of a repository never has to exactly match the byte-for-byte
// producer's `provenance.Repository` for VerifyRelease's strict comparison to
// succeed — both sides of that comparison flow from this same normalized map.
func LoadModuleTrust(workspaceDir string) (*corecomposition.TrustPolicy, map[string]string, error) {
	trust, names, err := loadModuleTrust(workspaceDir)
	return trust, names.overrides, err
}

type packageNames struct {
	overrides map[string]string
	prefixes  map[string]string
}

var validAssetPrefix = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

func loadModuleTrust(workspaceDir string) (*corecomposition.TrustPolicy, packageNames, error) {
	probe, err := loadWorkspaceProbe(workspaceDir)
	if err != nil {
		return nil, packageNames{}, err
	}
	if probe == nil {
		return nil, packageNames{}, nil
	}
	overrides := map[string]string{}
	for _, module := range probe.Modules {
		if module.Package != "" {
			overrides[module.Name] = module.Package
		}
	}
	if probe.ModuleTrust == nil {
		return nil, packageNames{overrides: overrides}, nil
	}
	repositories := make(map[string]string, len(probe.ModuleTrust.Repositories))
	for id, repository := range probe.ModuleTrust.Repositories {
		repositories[id] = normalizeRepositoryURL(repository)
	}
	seen := make(map[[2]string]string)
	for id, prefix := range probe.ModuleTrust.AssetPrefixes {
		repo, ok := repositories[id]
		if !ok || !validAssetPrefix.MatchString(prefix) {
			return nil, packageNames{}, fmt.Errorf("module-trust.asset-prefixes requires a declared repository and a filename prefix for package %q", id)
		}
		key := [2]string{strings.ToLower(repo), strings.ToLower(prefix)}
		if other, exists := seen[key]; exists {
			return nil, packageNames{}, fmt.Errorf("module-trust.asset-prefixes repeats %q for %q and %q", prefix, id, other)
		}
		seen[key] = id
	}
	signers := make(map[string]map[string]ed25519.PublicKey)
	for packageID, declarations := range probe.ModuleTrust.Signers {
		signers[packageID] = make(map[string]ed25519.PublicKey)
		for identity, encoded := range declarations {
			key, err := decodeTrustSignerKey(encoded)
			if err != nil {
				return nil, packageNames{}, fmt.Errorf("module-trust package %q signer %q: %w", packageID, identity, err)
			}
			signers[packageID][identity] = key
		}
	}
	buildSigners := make(map[string]map[string]ed25519.PublicKey)
	for packageID, declarations := range probe.ModuleTrust.BuildSigners {
		buildSigners[packageID] = make(map[string]ed25519.PublicKey)
		for identity, encoded := range declarations {
			key, err := decodeTrustSignerKey(encoded)
			if err != nil {
				return nil, packageNames{}, fmt.Errorf("module-trust package %q build signer %q: %w", packageID, identity, err)
			}
			buildSigners[packageID][identity] = key
		}
	}
	return &corecomposition.TrustPolicy{Repositories: repositories, Signers: signers, BuildSigners: buildSigners}, packageNames{overrides: overrides, prefixes: probe.ModuleTrust.AssetPrefixes}, nil
}

func decodeTrustSignerKey(encoded string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("decode base64 public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public key must be %d bytes, got %d", ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

// NearestOverlayDir returns the directory of the codefly.local.yaml that
// resources.LoadLocalOverlay would load starting from start (searching
// upward, nearest first, within start's repository: discovery.Repository, the
// bound core applies), or "" when there is none. Both
// `run`'s materialization and `doctor workspace`'s module-trust check must
// agree on this search so a directive in an ancestor overlay (the
// shared-monorepo layout) is honored identically by both, and so both find the
// GitResolvedRecordName sidecar that annotates that overlay.
func NearestOverlayDir(start string) string {
	directory, _ := discovery.Find(start, resources.LocalOverlayConfigurationName, discovery.Repository)
	return directory
}

// ResolutionRecordName is the machine-local sidecar that records what each
// CLI-materialized module resolved to, written beside the codefly.local.yaml
// whose entries it annotates. The overlay itself cannot hold that: core admits
// exactly one of path/worktree/pinned/git per entry, and it cannot load a
// `git`-only entry at all, so `run` must replace the user's `git: true` with
// the materialized `path:` — which would otherwise erase both how the module
// was materialized and the fact that the CLI, not the user, wrote that path.
//
// Each entry is a receipt: it binds the request it answered (canonical source,
// module subpath, requested version or constraint) to what that request
// resolved to (mode, exact version, path, and for a verified package its
// digest and commit). That makes the sidecar the boundary between a user
// checkout override and machine output — an overlay path matching a receipt is
// one this CLI wrote and may refresh, one that does not is the user editing
// the module in place — and it makes a machine path checkable against the
// request being made *now*, so a checkout materialized for an older version
// cannot be passed off as an answer to a newer one. The path comparison is
// exact rather than a cache-root prefix, so it keeps holding when CODEFLY_HOME
// moves.
const ResolutionRecordName = "codefly.local.resolved.yaml"

// ResolutionMode names how a module was materialized.
type ResolutionMode string

const (
	// ResolutionModeLocal reads a selected branch checkout.
	ResolutionModeLocal ResolutionMode = "local-worktree"

	// ResolutionModeVerified: pulled from the producer's signed module package
	// and checked against the workspace's `module-trust` policy.
	ResolutionModeVerified ResolutionMode = "verified"
	// ResolutionModeGit: cloned from the module's source at a tag under the
	// `resolve.<name>.git: true` opt-out; nothing about it is verified.
	ResolutionModeGit ResolutionMode = "git"
	// ResolutionModeDeclaredGit: the same clone, selected by the module's
	// committed `module-resolution` entry rather than by a machine-local overlay.
	// It is a mode of its own precisely so the receipt records *who* asked: a mode
	// recorded as `git` keeps a module on the clone after `run` has replaced the
	// overlay directive that said so with a path, which is right for the overlay
	// (nothing else still says it) and wrong for a declaration (the workspace
	// still says it, and stops saying it the moment the key is dropped).
	ResolutionModeDeclaredGit ResolutionMode = "declared-git"
	// ResolutionModeOverlayVerified: the same verified package as
	// ResolutionModeVerified, selected by the machine-local `resolve.<name>.pinned:
	// true` rather than by default. It is the exact mirror of the
	// git/declared-git pair, and exists for the same reason: `run` must replace
	// the directive with the path it produced (core admits one of
	// path/worktree/pinned/git per entry), so without a mode that records who
	// asked, a consumed `pinned: true` is indistinguishable from a module that
	// happened to be verified — and a committed `git` declaration would take the
	// module back on the very next run, undoing the opt-in after one run.
	ResolutionModeOverlayVerified ResolutionMode = "overlay-verified"
	// ResolutionModeCommit: cloned from the module's source at the exact commit
	// the composition pins (a full 40-hex SHA as `version:`). Nothing is
	// verified — no module package is published at a commit — so it is selected
	// by the pin itself rather than by any opt-out: a commit pin is for
	// validation, where a cell composes modules at commits and the tag is cut
	// once the cell is green. A release still needs a tag.
	ResolutionModeCommit ResolutionMode = "commit"
)

// Unverified reports whether mode materializes the module by cloning its source
// — nothing signature- or digest-checked — however that clone was selected.
func (mode ResolutionMode) Unverified() bool {
	return mode == ResolutionModeGit || mode == ResolutionModeDeclaredGit || mode == ResolutionModeCommit || mode == ResolutionModeLocal
}

// SelectedByOverlay reports whether mode was chosen by a machine-local overlay
// directive rather than by the committed manifest or by default. Such a mode
// outlives the directive that set it, because `run` consumes that directive.
func (mode ResolutionMode) SelectedByOverlay() bool {
	return mode == ResolutionModeGit || mode == ResolutionModeOverlayVerified
}

// ResolutionReceipt is one materialization: the request it answered, and what
// that request resolved to.
type ResolutionReceipt struct {
	Source string `yaml:"source"`
	Module string `yaml:"module,omitempty"`
	// Service names the single service this materialization was pulled for,
	// empty for a whole-module one. A service receipt is keyed "<module>/<service>"
	// and records the request the OVERLAY made, because the overlay directive that
	// asked for it is replaced by the path it produced — unlike a module, whose
	// request also lives in committed config.
	Service   string         `yaml:"service,omitempty"`
	Requested string         `yaml:"requested"`
	Mode      ResolutionMode `yaml:"mode"`
	Version   string         `yaml:"version"`
	Path      string         `yaml:"path"`
	Digest    string         `yaml:"digest,omitempty"`
	Commit    string         `yaml:"commit,omitempty"`
}

// Answers reports whether the receipt was produced for exactly the request ref
// and mode make now: same canonical source and module subpath, same requested
// version or constraint, same materialization mode. A receipt that answers a
// different request — or a migrated one that records no request at all — says
// nothing about whether its path is a valid resolution today, however recently
// it was written.
func (receipt *ResolutionReceipt) Answers(ref *resources.ModuleReference, mode ResolutionMode) bool {
	if receipt == nil || receipt.Path == "" || receipt.Version == "" {
		return false
	}
	return receipt.Source == ref.Source &&
		receipt.Module == ref.Module &&
		requestedVersion(receipt.Requested) == requestedVersion(ref.Version) &&
		receipt.Mode == mode
}

// ResolvedPath is the path this receipt records, or "" when there is no
// receipt at all — the caller's usual question is whether an overlay path is
// the one the CLI wrote, and a missing receipt answers "no" rather than
// erroring.
func (receipt *ResolutionReceipt) ResolvedPath() string {
	if receipt == nil {
		return ""
	}
	return receipt.Path
}

// requestedVersion canonicalizes a committed version constraint so that two
// spellings of the same request compare equal: an absent version and an
// explicit `latest`, and a bare semver with or without the conventional "v"
// prefix (resolvePinnedTag and exactPinnedVersion already resolve those two to
// the same artifact, so treating them as different requests would invalidate a
// receipt that does answer the request). A constraint expression is left alone.
func requestedVersion(version string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		return latestVersion
	}
	bare := strings.TrimPrefix(version, "v")
	if _, err := semver.NewVersion(bare); err == nil {
		return bare
	}
	return version
}

// resolutionRecord is the sidecar's document.
type resolutionRecord struct {
	Resolved map[string]*ResolutionReceipt `yaml:"resolved"`
	// GitResolved is this file's pre-receipt form: module name to the clone
	// directory it resolved to, recording nothing about the request that
	// produced it. It is still read so an existing record keeps its module on
	// the git opt-out across the upgrade, and so the path it names is still
	// recognized as machine output rather than a user checkout. It is never
	// written back, and the receipt it migrates to answers no request until
	// `run` re-materializes the module and writes a full one.
	GitResolved map[string]string `yaml:"git-resolved,omitempty"`
}

// LoadResolutionReceipts reads the receipts recorded beside the overlay in dir.
// An absent sidecar is the normal case and yields an empty map; an unreadable
// or malformed one is an error, because silently reading it as empty would
// downgrade a module the user opted out of verification for back into verified
// resolution and report the failure as missing module-trust.
func LoadResolutionReceipts(dir string) (map[string]*ResolutionReceipt, error) {
	data, err := os.ReadFile(filepath.Join(dir, ResolutionRecordName))
	if os.IsNotExist(err) {
		return map[string]*ResolutionReceipt{}, nil
	}
	if err != nil {
		return nil, err
	}
	var record resolutionRecord
	if err := yaml.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ResolutionRecordName, err)
	}
	receipts := record.Resolved
	if receipts == nil {
		receipts = map[string]*ResolutionReceipt{}
	}
	for name, path := range record.GitResolved {
		if _, ok := receipts[name]; !ok {
			receipts[name] = &ResolutionReceipt{Mode: ResolutionModeGit, Path: path}
		}
	}
	return receipts, nil
}

// SaveResolutionReceipts writes the receipts as the sidecar beside the overlay
// in dir.
func SaveResolutionReceipts(ctx context.Context, dir string, receipts map[string]*ResolutionReceipt) error {
	data, err := yaml.Marshal(&resolutionRecord{Resolved: receipts})
	if err != nil {
		return err
	}
	return shared.WriteFileAtomic(ctx, filepath.Join(dir, ResolutionRecordName), data, 0o600)
}

// ResolutionModeFor decides how a module is materialized, expressed as the mode
// a receipt records — so a caller comparing a receipt against the current
// request and a caller choosing how to materialize cannot drift apart. `run`
// and `doctor workspace` must answer it identically, or doctor reports a module
// as needing module-trust that run resolves by cloning; sharing the predicate is
// what keeps them in step.
//
// The precedence is machine-local first, committed second, defaulted last. The
// machine-local answer is read from the overlay directive when one is still
// there, and from the receipt once `run` has consumed it — core admits exactly
// one of path/worktree/pinned/git per overlay entry, so materializing a module
// necessarily destroys the directive that selected it, and the receipt is the
// only thing that carries the choice forward. Both directions are carried, or
// the opt-in would last exactly one successful run while the opt-out was
// forever:
//
//  1. An overlay directive is the user speaking on this machine now, so it wins:
//     `git: true` opts out of verification, `pinned: true` revokes a previous
//     opt-out (without it the recorded choice would be sticky, and a user who
//     set up module-trust could never get verified resolution back).
//  2. A receipt recording an overlay-selected mode is that same user, still
//     speaking, through the directive `run` consumed. `git` keeps the module on
//     the clone; `overlay-verified` keeps it on the verified package even when
//     the workspace declares git. Either is revoked by the opposite directive in
//     case 1, or by dropping the module from the resolution record.
//  3. A committed `module-resolution` entry declares the opt-out for every
//     machine. It outranks a *defaulted* receipt rather than falling in behind
//     it, so dropping the key once the producer publishes a package returns the
//     module to verified resolution with no other edit — a receipt that still
//     said `declared-git` would otherwise keep cloning a module the workspace no
//     longer asks to.
//  4. Otherwise the module resolves verified, the default.
//
// A reference pinned at a commit precedes all four: there is no package to
// verify at a commit, so no directive or declaration can make it resolve any
// other way than by cloning that commit.
func ResolutionModeFor(ref *resources.ModuleReference, directive *resources.ModuleResolveDirective, receipt *ResolutionReceipt, declared WorkspaceResolution) ResolutionMode {
	switch {
	case ref != nil && IsCommitPin(ref.Version):
		return ResolutionModeCommit
	case directive != nil && directive.Git:
		return ResolutionModeGit
	case directive != nil && directive.Pinned:
		return ResolutionModeOverlayVerified
	case receipt != nil && receipt.Mode.SelectedByOverlay():
		return receipt.Mode
	case declared == WorkspaceResolutionGit:
		return ResolutionModeDeclaredGit
	default:
		return ResolutionModeVerified
	}
}

func requirePublishedSources(ctx context.Context, operation string) error {
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return err
	}
	if selection != nil {
		return fmt.Errorf("%s requires published sources; disable local source selection", operation)
	}
	return nil
}
