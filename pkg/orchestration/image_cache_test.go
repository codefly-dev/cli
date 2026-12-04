package orchestration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/cli/pkg/modulecache"

	"github.com/codefly-dev/cli/pkg/environments"
	coreservices "github.com/codefly-dev/core/agents/services"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/services"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"gopkg.in/yaml.v3"
)

// dockerStub stands in for the container engine at the only boundary an image
// build crosses. It counts `buildx build` invocations — the whole point of the
// cache is that the second one does not happen — and hands each build a fresh
// manifest digest, so a digest that did not move proves an image was kept rather
// than rebuilt to the same bytes by accident.
type dockerStub struct {
	dir string
}

func installDockerStub(t *testing.T, registryServes bool) *dockerStub {
	t.Helper()
	stub := newDockerStub(t, registryServes)
	t.Setenv("PATH", stub.path())
	return stub
}

func (stub *dockerStub) path() string {
	return stub.dir + string(os.PathListSeparator) + os.Getenv("PATH")
}

func newDockerStub(t *testing.T, registryServes bool) *dockerStub {
	t.Helper()
	dir := t.TempDir()
	missing := ""
	if !registryServes {
		missing = "exit 1"
	}
	script := `#!/bin/sh
set -e
STATE="` + dir + `"
record() { printf '%s\n' "$1" >> "$STATE/calls"; }
case "$1 $2" in
"buildx build")
  record build
  printf '%s\n' "$*" >> "$STATE/build-args"
  count=0
  if [ -f "$STATE/count" ]; then read -r count < "$STATE/count"; fi
  count=$((count+1))
  printf '%s\n' "$count" > "$STATE/count"
  metadata=""
  previous=""
  for argument in "$@"; do
    if [ "$previous" = "--metadata-file" ]; then metadata="$argument"; fi
    previous="$argument"
  done
  if [ -n "$metadata" ]; then
    printf '{"containerimage.digest":"sha256:%064d"}' "$count" > "$metadata"
  fi
  if [ -f "$STATE/hook" ]; then . "$STATE/hook"; rm -f "$STATE/hook"; fi
  exit 0
  ;;
"buildx imagetools")
  record imagetools
  ` + missing + `
  printf '{"mediaType":"application/vnd.oci.image.index.v1+json","stub":true}'
  exit 0
  ;;
"image inspect")
  record inspect
  if [ "$4" = '{{json .RepoDigests}}' ]; then
    # The digest is the inspected image's own repository's, as docker answers.
    name=${5%%@*}; name=${name%:*}
    printf '["%s@sha256:%064d"]\n' "$name" 7
    exit 0
  fi
  printf 'sha256:%064d\n' 7
  exit 0
  ;;
esac
record "unexpected $*"
exit 1
`
	path := filepath.Join(dir, "docker")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return &dockerStub{dir: dir}
}

func (stub *dockerStub) calls(t *testing.T, kind string) int {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join(stub.dir, "calls"))
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(payload)), "\n") {
		if line == kind {
			count++
		}
		require.NotContains(t, line, "unexpected", "the build made a container-engine call the stub does not model")
	}
	return count
}

// editDuringBuild arranges for path to be rewritten from inside the next
// `buildx build`, which is where a developer's editor lands during a build that
// takes minutes.
func (stub *dockerStub) editDuringBuild(t *testing.T, path, content string) {
	t.Helper()
	staged := filepath.Join(stub.dir, "edited")
	require.NoError(t, os.WriteFile(staged, []byte(content), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stub.dir, "hook"), []byte("cp '"+staged+"' '"+path+"'\n"), 0o644))
}

// imageCachePeer is the agent side of the build: it emits the same recipe tree
// on every call, so a key that moves between two builds moved because something
// in the workspace moved, not because the agent re-rendered differently.
type imageCachePeer struct {
	builderv1.UnimplementedBuilderServer
	// goModules makes the recipe declare its Go module graph for prefetching.
	goModules bool
	// image is the recipe's image; empty means example.test/app:v1.
	image string
	// gitSources makes the recipe declare a locked git commit for prefetching:
	// commitOne, or gitCommit when set.
	gitSources bool
	gitCommit  string
}

func (*imageCachePeer) BuildCapabilities(context.Context, *builderv1.BuildCapabilitiesRequest) (*builderv1.BuildCapabilitiesResponse, error) {
	return &builderv1.BuildCapabilitiesResponse{BuildxSelection: true}, nil
}

func (peer *imageCachePeer) Build(_ context.Context, request *builderv1.BuildRequest) (*builderv1.BuildResponse, error) {
	output := request.GetOutputDirectory()
	if err := os.MkdirAll(output, 0o755); err != nil {
		return nil, err
	}
	for name, content := range map[string]string{
		"Dockerfile":   "FROM scratch\nCOPY code /app\n",
		"dockerignore": "notes.md\n",
	} {
		if err := os.WriteFile(filepath.Join(output, name), []byte(content), 0o644); err != nil {
			return nil, err
		}
	}
	var options []coreservices.RecipeOption
	if peer.goModules {
		options = append(options, coreservices.WithGoModuleDownloads(&builderv1.GoModuleDownload{ModuleRoot: "code", ProxyContext: "gomodproxy"}))
	}
	if peer.gitSources {
		commit := peer.gitCommit
		if commit == "" {
			commit = commitOne
		}
		options = append(options, coreservices.WithGitSourceDownloads(&builderv1.GitSourceDownload{Repository: gitSourceURL, Commit: commit, MirrorContext: "gitsources"}))
	}
	plan, err := coreservices.SingleImageBuildPlan(output, peer.imageName(), coreservices.RecipeBuildPlatforms(), []string{"Dockerfile", "dockerignore"}, options...)
	if err != nil {
		return nil, err
	}
	return &builderv1.BuildResponse{
		State:  &builderv1.BuildStatus{State: builderv1.BuildStatus_SUCCESS},
		Result: &builderv1.BuildResult{Kind: &builderv1.BuildResult_DockerBuildPlan{DockerBuildPlan: plan}},
	}, nil
}

// imageCacheHarness is one workspace holding one service, built repeatedly
// through the real Builder against the docker stub.
type imageCacheHarness struct {
	docker       *dockerStub
	peer         *imageCachePeer
	workspaceDir string
	serviceDir   string
	client       *coreservices.BuilderAgent
	push         bool
	rebuild      bool
	// env is the environment the build targets, nil for none.
	env *environments.Environment
	// agentOverride, when set, is the version the workspace's agent-overrides
	// moves the service's agent to, away from the 0.1.0 its own file pins.
	agentOverride string
	// noCapture builds without asking for the pushed digest, as a deploy does.
	noCapture bool
	// goCalls records every go command the prefetch of each build runs.
	goCalls []goCall
	// goMods records the go.mod each go command the prefetch runs reads.
	goMods []string
}

func newImageCacheHarness(t *testing.T, push, registryServes bool) *imageCacheHarness {
	t.Helper()
	stub := installDockerStub(t, registryServes)
	server := grpc.NewServer()
	peer := &imageCachePeer{}
	builderv1.RegisterBuilderServer(server, peer)
	conn, err := grpc.NewClient(serveGRPC(t, server), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	workspaceDir := t.TempDir()
	serviceDir := filepath.Join(workspaceDir, "modules", "saas", "services", "api")
	harness := &imageCacheHarness{
		docker:       stub,
		peer:         peer,
		workspaceDir: workspaceDir,
		serviceDir:   serviceDir,
		client:       &coreservices.BuilderAgent{BuilderClient: builderv1.NewBuilderClient(conn)},
		push:         push,
	}
	harness.write(t, filepath.Join(serviceDir, "service.codefly.yaml"),
		"name: api\nversion: 1.0.0\nagent:\n  kind: codefly:service\n  publisher: codefly.dev\n  name: go\n  version: 0.1.0\n")
	harness.write(t, filepath.Join(serviceDir, "code", "main.go"), "package main\n\nfunc main() {}\n")
	harness.write(t, filepath.Join(serviceDir, "code", "go.mod"), "module example.test/api\n\ngo 1.25\n")
	harness.write(t, filepath.Join(serviceDir, "code", "go.sum"), "")
	harness.write(t, filepath.Join(serviceDir, "notes.md"), "scratch\n")
	harness.write(t, filepath.Join(workspaceDir, "configurations", "local.codefly.yaml"), "name: local\nvalue: one\n")
	return harness
}

// composition is the workspace and the service as the module composes it: the
// service's own file pins agent codefly.dev/go 0.1.0, and an agentOverride moves
// the loaded service to another version the way core applies agent-overrides.
func (harness *imageCacheHarness) composition(t *testing.T) (*resources.Workspace, *resources.Service) {
	t.Helper()
	workspace := &resources.Workspace{Name: "platform"}
	workspace.WithDir(harness.workspaceDir)
	agent := &resources.Agent{Kind: resources.ServiceAgent, Publisher: "codefly.dev", Name: "go", Version: "0.1.0"}
	if harness.agentOverride != "" {
		var node yaml.Node
		require.NoError(t, yaml.Unmarshal([]byte("codefly.dev/go: "+harness.agentOverride+"\n"), &node))
		workspace.Extensions = map[string]resources.YAMLValue{resources.AgentOverridesKey: {Node: *node.Content[0]}}
		agent = &resources.Agent{Kind: resources.ServiceAgent, Publisher: "codefly.dev", Name: "go", Version: harness.agentOverride}
	}
	service := &resources.Service{Name: "api", Version: "1.0.0", Agent: agent}
	service.WithDir(harness.serviceDir)
	return workspace, service
}

// buildArgs is the argv of every `buildx build` the stub ran, in order.
func (stub *dockerStub) buildArgs(t *testing.T) []string {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join(stub.dir, "build-args"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(payload)), "\n")
}

func (harness *imageCacheHarness) write(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func (harness *imageCacheHarness) read(t *testing.T, path string) string {
	t.Helper()
	payload, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(payload)
}

// build runs one full Builder.Build and returns the image identity it resolved:
// the pushed manifest digest, or the loaded image id for a build that does not
// push.
func (harness *imageCacheHarness) build(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	workspace, service := harness.composition(t)
	instance := &services.Instance{Service: service, Identity: &resources.ServiceIdentity{Name: "api", Module: "saas"}}
	instance.Builder = &services.BuilderInstance{Instance: instance, Builder: harness.client}
	world := &World{
		Workspace:          workspace,
		Env:                harness.env,
		Push:               harness.push,
		CaptureImageDigest: harness.push && !harness.noCapture,
		BuildxBuilder:      "stub",
		RebuildImages:      harness.rebuild,
	}
	prefetch := newGoModulePrefetch()
	prefetch.run = harness.goRun()
	world.goModulePrefetch = prefetch
	t.Cleanup(func() { require.NoError(t, prefetch.Close()) })
	t.Cleanup(func() { require.NoError(t, world.gitSourcePrefetch.Close()) })
	build, err := harness.run(ctx, instance, world)
	require.NoError(t, err)
	if harness.push {
		require.NotEmpty(t, build.ImageDigest())
		return build.ImageDigest()
	}
	entry, found := build.imageBuildCache().lookup(harness.key(t), instance.Unique(), false)
	require.True(t, found, "a local build records the image it loaded")
	return entry.ImageID
}

// key is the single entry the harness's one recipe records.
func (harness *imageCacheHarness) key(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(harness.workspaceDir, filepath.FromSlash(imageCacheDir)))
	require.NoError(t, err)
	require.Len(t, entries, 1, "one recipe records one entry")
	return "sha256:" + strings.TrimSuffix(entries[0].Name(), ".json")
}

// A configuration-only change is the case this exists for: the value the service
// reads moves, nothing the image is built from does, and the image keeps its
// digest instead of being rebuilt. The second build also proves the recipe
// archive the first one recorded beside the service does not invalidate its own
// identity — that would rebuild on every second run, forever.
func TestImageIsKeptWhenNoImageInputChanged(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	first := harness.build(t)
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	require.DirExists(t, filepath.Join(harness.serviceDir, buildRecipeArchiveDir, "0.1.0"))

	harness.write(t, filepath.Join(harness.workspaceDir, "configurations", "local.codefly.yaml"), "name: local\nvalue: two\n")
	require.Equal(t, first, harness.build(t))
	require.Equal(t, 1, harness.docker.calls(t, "build"), "a configuration edit must not reach the image build")

	// The same holds for a file inside the build context that the recipe's own
	// ignore policy excludes: Docker never sends it, so it is not an input.
	harness.write(t, filepath.Join(harness.serviceDir, "notes.md"), "rewritten\n")
	require.Equal(t, first, harness.build(t))
	require.Equal(t, 1, harness.docker.calls(t, "build"))
}

// The regression this must never create. A source edit in a language whose
// dependency manifest did not move is the exact shape that a cache keyed on a
// dependency hash serves stale, and the failure presents as the code not
// working rather than as the build being old. The manifests are read back to
// show the test really did leave them alone.
func TestSourceEditAlwaysProducesANewImageEvenWithNoManifestChange(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	manifest := filepath.Join(harness.serviceDir, "code", "go.mod")
	sum := filepath.Join(harness.serviceDir, "code", "go.sum")
	before, beforeSum := harness.read(t, manifest), harness.read(t, sum)

	first := harness.build(t)
	harness.write(t, filepath.Join(harness.serviceDir, "code", "main.go"), "package main\n\nfunc main() { println(\"fixed\") }\n")
	second := harness.build(t)

	require.Equal(t, before, harness.read(t, manifest), "the dependency manifest must not have moved")
	require.Equal(t, beforeSum, harness.read(t, sum), "the dependency lock must not have moved")
	require.NotEqual(t, first, second, "a source edit must produce a new image")
	require.Equal(t, 2, harness.docker.calls(t, "build"))
}

// Every shape of change inside the build context moves the identity, not only an
// edit to a file that already existed.
func TestEveryContextChangeMovesTheImageIdentity(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *imageCacheHarness){
		"file added": func(t *testing.T, harness *imageCacheHarness) {
			harness.write(t, filepath.Join(harness.serviceDir, "code", "extra.go"), "package main\n")
		},
		"file removed": func(t *testing.T, harness *imageCacheHarness) {
			require.NoError(t, os.Remove(filepath.Join(harness.serviceDir, "code", "main.go")))
		},
		"file renamed": func(t *testing.T, harness *imageCacheHarness) {
			code := filepath.Join(harness.serviceDir, "code")
			require.NoError(t, os.Rename(filepath.Join(code, "main.go"), filepath.Join(code, "entry.go")))
		},
		"mode changed": func(t *testing.T, harness *imageCacheHarness) {
			require.NoError(t, os.Chmod(filepath.Join(harness.serviceDir, "code", "main.go"), 0o755))
		},
		"file replaced by a symlink": func(t *testing.T, harness *imageCacheHarness) {
			path := filepath.Join(harness.serviceDir, "code", "main.go")
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Symlink("elsewhere.go", path))
		},
		"dependency manifest changed": func(t *testing.T, harness *imageCacheHarness) {
			harness.write(t, filepath.Join(harness.serviceDir, "code", "go.mod"), "module example.test/api\n\ngo 1.25\n\nrequire example.test/dep v1.0.0\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newImageCacheHarness(t, true, true)
			first := harness.build(t)
			change(t, harness)
			require.NotEqual(t, first, harness.build(t))
			require.Equal(t, 2, harness.docker.calls(t, "build"))
		})
	}
}

// A build that never pushes has no registry manifest, so its entry is bound to
// the image the daemon holds and is verified against it.
func TestLocalBuildKeepsTheLoadedImageWhenNoInputChanged(t *testing.T) {
	harness := newImageCacheHarness(t, false, true)
	first := harness.build(t)
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	harness.write(t, filepath.Join(harness.workspaceDir, "configurations", "local.codefly.yaml"), "name: local\nvalue: two\n")
	require.Equal(t, first, harness.build(t))
	require.Equal(t, 1, harness.docker.calls(t, "build"))
}

// The escape hatch has to work without an input changing, because it exists for
// the case where someone suspects the cache rather than the code.
func TestRebuildBuildsEvenWhenNoInputChanged(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	first := harness.build(t)
	harness.rebuild = true
	require.NotEqual(t, first, harness.build(t))
	require.Equal(t, 2, harness.docker.calls(t, "build"))
}

// An entry is a claim about an image, not the image. A registry that no longer
// serves the recorded manifest must produce a build, not a reference to nothing.
func TestAVanishedImageIsRebuiltRatherThanReused(t *testing.T) {
	harness := newImageCacheHarness(t, true, false)
	first := harness.build(t)
	second := harness.build(t)
	require.NotEqual(t, first, second)
	require.Equal(t, 2, harness.docker.calls(t, "build"))
}

// A render whose images are up to date used to download every Go service's
// module graph into a fresh cache and only then find that no image input had
// changed — minutes per service for nothing. The decision now precedes the
// fetch: the second build fetches nothing and builds nothing, and an edit to
// the source fetches again before it builds.
func TestAnUpToDateImageFetchesNoGoModules(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	harness.peer.goModules = true
	first := harness.build(t)
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	require.Len(t, harness.goCalls, 2, "the first build fetches the declared module graph")

	require.Equal(t, first, harness.build(t))
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	require.Len(t, harness.goCalls, 2, "an image built from these inputs needs no fetch")

	harness.write(t, filepath.Join(harness.serviceDir, "code", "main.go"), "package main\n\nfunc main() { println() }\n")
	require.NotEqual(t, first, harness.build(t))
	require.Equal(t, 2, harness.docker.calls(t, "build"))
	require.Len(t, harness.goCalls, 4, "a changed input is fetched before it is built")
}

// TestAnUpToDateImageFetchesNoGitSources is the same plan phase for a declared
// git source: fetched before the first build and handed to it as the mirror
// context, not fetched for an image already built from these inputs, and a
// changed commit is a new identity, fetched and built.
func TestAnUpToDateImageFetchesNoGitSources(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	harness.peer.gitSources = true
	repository, locked := gitSourceRepository(t, "sha1")
	latest, err := exec.Command("git", "--git-dir="+strings.TrimPrefix(repository, "file://"), "rev-parse", "main").Output()
	require.NoError(t, err)
	harness.peer.gitCommit = locked
	config := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(config, []byte(fmt.Sprintf("[url %q]\n insteadOf = %s\n", repository, gitSourceURL)), 0600))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	// Count actual host fetches and inspect the locked refspec, independently of the container build stub.
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	fetchLog := filepath.Join(dir, "fetches")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
for arg do
  if [ "$arg" = fetch ]; then printf '%s\n' "$*" >> "$FETCH_LOG"; break; fi
done
exec "$REAL_GIT" "$@"
`), 0700))
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("FETCH_LOG", fetchLog)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fetches := func() []string {
		b, err := os.ReadFile(fetchLog)
		require.NoError(t, err)
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(harness.docker.dir, "hook"), []byte(`printf '%s\n' "$@" > "$STATE/args"`+"\n"), 0o644))
	first := harness.build(t)
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	require.Len(t, fetches(), 1, "the first build fetches the declared commit")
	args, err := os.ReadFile(filepath.Join(harness.docker.dir, "args"))
	require.NoError(t, err)
	require.Contains(t, string(args), "--build-context\ngitsources=")

	require.Equal(t, first, harness.build(t))
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	require.Len(t, fetches(), 1, "an image built from these inputs needs no fetch")

	harness.peer.gitCommit = strings.TrimSpace(string(latest))
	require.NotEqual(t, first, harness.build(t))
	require.Equal(t, 2, harness.docker.calls(t, "build"))
	require.Len(t, fetches(), 2, "a changed commit is fetched before it is built")
	require.Contains(t, fetches()[1], "+"+harness.peer.gitCommit+":"+coreservices.GitSourceMirrorRef(harness.peer.gitCommit))
}

// TestPlaceholderProxiesNormalizeLikeFetchedPaths pins what lets the reuse
// decision precede the fetch: an identity reads a declared proxy as one
// placeholder whether or not its path exists yet, so the key a build recorded
// over fetched paths is the key a later plan phase computes before fetching.
func TestPlaceholderProxiesNormalizeLikeFetchedPaths(t *testing.T) {
	recipe := &builderv1.DockerBuildRecipe{Name: "app", GoModuleDownloads: []*builderv1.GoModuleDownload{
		{ModuleRoot: "code", ProxyContext: "gomodproxy"},
		{ModuleRoot: "lib", ProxyContext: "libproxy"},
	}}
	fetched := map[string]string{
		"gomodproxy": "/tmp/codefly-go-modules-1/modcache/cache/download",
		"libproxy":   "/tmp/codefly-go-modules-1/modcache/cache/download",
	}
	placeholders := placeholderProxies(recipe)
	require.Equal(t, map[string]string{"gomodproxy": proxyPlaceholder, "libproxy": proxyPlaceholder}, placeholders)
	none := resolvePrivateModuleBuild(func(string) (string, bool) { return "", false })
	normalized := func(proxies map[string]string) []string {
		args := append([]string{"buildx", "build", "-f", "/ws/api/Dockerfile"}, none.withProxies(proxies).buildxArgs(nil)...)
		return normalizedBuildxArgs(append(args, "/ws/api"), "/ws/api", "/ws/api/Dockerfile", proxies)
	}
	require.Equal(t, normalized(fetched), normalized(placeholders))
	require.Contains(t, normalized(placeholders), "gomodproxy="+proxyPlaceholder)
	require.Nil(t, placeholderProxies(&builderv1.DockerBuildRecipe{Name: "plain"}))
}

func TestNormalizedBuildxArgsBindsTheBuildAndNotWhereItRan(t *testing.T) {
	proxies := map[string]string{"proxy": "/tmp/codefly-go-modules-123/modcache/cache/download"}
	args := []string{
		"buildx", "build", "--builder", "remote-amd64", "--platform", "linux/amd64", "--push",
		"--metadata-file", "/tmp/codefly-build-metadata-9.json", "--build-arg", "VERSION=1",
		"--build-context", "proxy=" + proxies["proxy"],
		"-t", "repo/app:v1", "-f", "/ws/services/api/builder/Dockerfile", "/ws/services/api",
	}
	normalized := normalizedBuildxArgs(args, "/ws/services/api", "/ws/services/api/builder/Dockerfile", proxies)

	joined := strings.Join(normalized, " ")
	require.NotContains(t, joined, "remote-amd64", "where a build runs does not change the image it produces")
	require.NotContains(t, joined, "codefly-build-metadata", "where buildx writes its metadata is not an input")
	require.NotContains(t, joined, "codefly-go-modules", "the prefetch's per-run directory is not an input")
	require.NotContains(t, joined, "/ws/services/api", "the context's absolute location is not an input")
	// What the build was asked to produce stays, verbatim.
	require.Contains(t, joined, "--platform linux/amd64")
	require.Contains(t, joined, "--push")
	require.Contains(t, joined, "--build-arg VERSION=1")
	require.Contains(t, joined, "--build-context proxy={proxy}")
	require.Contains(t, joined, "-t repo/app:v1")
	require.Contains(t, joined, "-f {dockerfile}")
}

func TestDigestReferenceReplacesTheTagWithTheRecordedManifest(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for image, want := range map[string]string{
		"example.test/app:v1":             "example.test/app@" + digest,
		"registry.local:5000/team/app:v1": "registry.local:5000/team/app@" + digest,
		"registry.local:5000/team/app":    "registry.local:5000/team/app@" + digest,
		"app":                             "app@" + digest,
	} {
		reference, ok := digestReference(image, digest)
		require.True(t, ok, image)
		require.Equal(t, want, reference)
	}
	_, ok := digestReference("example.test/app:v1", "not-a-digest")
	require.False(t, ok, "an entry with no sha256 manifest cannot be verified")
}

// identityFixture is one recipe on disk, keyed repeatedly with controlled
// inputs. It exists for the bindings that have no file in the build context to
// move: a Go module root's manifests, and a base image whose tag stays put while
// the manifest it names does not.
type identityFixture struct {
	service string
	output  string
	scope   imageBuildScope
	// mirrors is the environment's declared registry mirrors, read by the
	// base-image resolution. Nil for every fixture that is not about them.
	mirrors map[string]string
}

func newIdentityFixture(t *testing.T, dockerfile string, emitted ...string) *identityFixture {
	t.Helper()
	workspace := t.TempDir()
	service := filepath.Join(workspace, "svc")
	output := filepath.Join(service, "builder")
	require.NoError(t, os.MkdirAll(filepath.Join(service, "code"), 0o755))
	require.NoError(t, os.MkdirAll(output, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(output, "Dockerfile"), []byte(dockerfile), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(service, "code", "main.go"), []byte("package main\n"), 0o644))
	for _, name := range emitted {
		if name != "Dockerfile" {
			require.NoError(t, os.WriteFile(filepath.Join(output, name), []byte("notes.md\n"), 0o644))
		}
	}
	return &identityFixture{
		service: service,
		output:  output,
		scope: imageBuildScope{
			OutputDir:    output,
			ContextDir:   resolvedDir(t.Context(), service),
			WorkspaceDir: workspace,
		},
	}
}

func (fixture *identityFixture) write(t *testing.T, relative, content string) {
	t.Helper()
	path := filepath.Join(fixture.service, filepath.FromSlash(relative))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func (fixture *identityFixture) key(t *testing.T, emitted []string, options ...func(*builderv1.DockerBuildRecipe)) string {
	t.Helper()
	plan, err := coreservices.SingleImageBuildPlan(fixture.output, "example.test/app:v1", []string{"linux/amd64"}, emitted)
	require.NoError(t, err)
	recipe := plan.GetRecipes()[0]
	for _, option := range options {
		option(recipe)
	}
	dockerfilePath := filepath.Join(fixture.output, "Dockerfile")
	args := []string{"buildx", "build", "-t", recipe.GetImage(), "-f", dockerfilePath, fixture.scope.ContextDir}
	identity, err := imageBuildIdentity(t.Context(), recipe, plan, fixture.scope, dockerfilePath, "", args, nil, fixture.mirrors)
	require.NoError(t, err)
	require.NotEmpty(t, identity.Key)
	return identity.Key
}

// A declared Go module root's dependency declaration decides what the prefetch
// downloads and therefore what the image compiles, and the prefetch reads it off
// the filesystem where no ignore policy applies. So it has to be bound whatever
// the ignore policy says about it.
func TestDeclaredGoModuleManifestsAreBoundThroughAnIgnorePolicyThatExcludesThem(t *testing.T) {
	fixture := newIdentityFixture(t, "FROM scratch\nCOPY code /app\n", "Dockerfile", "dockerignore")
	// A policy that takes the manifests out of the docker context entirely.
	require.NoError(t, os.WriteFile(filepath.Join(fixture.output, "dockerignore"), []byte("code/go.mod\ncode/go.sum\n"), 0o644))
	fixture.write(t, "code/go.mod", "module example.test/api\n\ngo 1.25\n")
	fixture.write(t, "code/go.sum", "example.test/dep v1.0.0 h1:AAAA=\n")
	declared := func(recipe *builderv1.DockerBuildRecipe) {
		recipe.GoModuleDownloads = []*builderv1.GoModuleDownload{{ModuleRoot: "code", ProxyContext: "proxy"}}
	}
	emitted := []string{"Dockerfile", "dockerignore"}

	first := fixture.key(t, emitted, declared)
	fixture.write(t, "code/go.sum", "example.test/dep v2.0.0 h1:BBBB=\n")
	afterLock := fixture.key(t, emitted, declared)
	require.NotEqual(t, first, afterLock, "a lock change must move the key even when the policy hides it from the context")

	// Compared with the key taken after the lock change: against the first key
	// the lock change alone made the two differ, and a go.mod left out of the
	// key (a stale image reused for new requirements) passed.
	fixture.write(t, "code/go.mod", "module example.test/api\n\ngo 1.25\n\nrequire example.test/dep v2.0.0\n")
	require.NotEqual(t, afterLock, fixture.key(t, emitted, declared), "a go.mod change must move the key on its own")

	// A recipe declaring no download does not bind them, because nothing reads
	// them outside the context in that case: a manifest changed between two
	// keys leaves them equal.
	undeclared := fixture.key(t, emitted)
	fixture.write(t, "code/go.sum", "example.test/dep v3.0.0 h1:CCCC=\n")
	fixture.write(t, "code/go.mod", "module example.test/api\n\ngo 1.25\n\nrequire example.test/dep v3.0.0\n")
	require.Equal(t, undeclared, fixture.key(t, emitted), "a recipe with no declared download does not bind manifests the context excludes")
}

func TestDeclaredGoModuleRootOutsideTheContextRefusesToCache(t *testing.T) {
	fixture := newIdentityFixture(t, "FROM scratch\nCOPY code /app\n", "Dockerfile")
	plan, err := coreservices.SingleImageBuildPlan(fixture.output, "example.test/app:v1", []string{"linux/amd64"}, []string{"Dockerfile"})
	require.NoError(t, err)
	recipe := plan.GetRecipes()[0]
	recipe.GoModuleDownloads = []*builderv1.GoModuleDownload{{ModuleRoot: "../elsewhere", ProxyContext: "proxy"}}
	dockerfilePath := filepath.Join(fixture.output, "Dockerfile")
	_, err = imageBuildIdentity(t.Context(), recipe, plan, fixture.scope, dockerfilePath, "", []string{"buildx", "build"}, nil, nil)
	require.ErrorContains(t, err, "outside its build context")
}

// A base image is named by a tag that is re-pushed whenever the base is patched,
// so the key has to bind the manifest the tag resolves to and not the tag.
func TestBaseImageIsBoundByItsResolvedManifestAndNotItsTag(t *testing.T) {
	fixture := newIdentityFixture(t, "FROM example.test/base:stable\nCOPY code /app\n", "Dockerfile")
	emitted := []string{"Dockerfile"}
	resolved := "sha256:" + strings.Repeat("a", 64)
	previous := resolveImageManifestDigest
	t.Cleanup(func() { resolveImageManifestDigest = previous })
	var asked []string
	resolveImageManifestDigest = func(_ context.Context, reference, _ string) (string, error) {
		asked = append(asked, reference)
		return resolved, nil
	}

	first := fixture.key(t, emitted)
	require.Equal(t, []string{"example.test/base:stable"}, asked, "the base reference is resolved, not read as text")

	// The tag has not moved; the manifest behind it has. This is what a patched
	// base looks like from here, and it must not read as an unchanged input.
	resolved = "sha256:" + strings.Repeat("b", 64)
	require.NotEqual(t, first, fixture.key(t, emitted))
}

func TestUnresolvableBaseImageRefusesToCache(t *testing.T) {
	fixture := newIdentityFixture(t, "FROM example.test/base:stable\n", "Dockerfile")
	previous := resolveImageManifestDigest
	t.Cleanup(func() { resolveImageManifestDigest = previous })
	resolveImageManifestDigest = func(context.Context, string, string) (string, error) {
		return "", fmt.Errorf("registry unreachable")
	}
	plan, err := coreservices.SingleImageBuildPlan(fixture.output, "example.test/app:v1", []string{"linux/amd64"}, []string{"Dockerfile"})
	require.NoError(t, err)
	dockerfilePath := filepath.Join(fixture.output, "Dockerfile")
	_, err = imageBuildIdentity(t.Context(), plan.GetRecipes()[0], plan, fixture.scope, dockerfilePath, "", []string{"buildx", "build"}, nil, nil)
	require.ErrorContains(t, err, "resolve base image example.test/base:stable")
}

func TestExternalBaseReferencesSkipsStagesAndScratchAndRefusesAnUnresolvedValue(t *testing.T) {
	dir := t.TempDir()
	write := func(content string) string {
		path := filepath.Join(dir, "Dockerfile")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		return path
	}

	references, err := externalBaseReferences(write(
		"FROM example.test/build:1 AS builder\nRUN true\nFROM builder AS test\nFROM example.test/run:2\nCOPY --from=builder /a /a\n"))
	require.NoError(t, err)
	require.Equal(t, []string{"example.test/build:1", "example.test/run:2"}, references,
		"a reference naming an earlier stage is not an external image")

	references, err = externalBaseReferences(write("FROM scratch\nCOPY a /a\n"))
	require.NoError(t, err)
	require.Empty(t, references)

	references, err = externalBaseReferences(write("FROM example.test/base:1\nFROM example.test/base:1\n"))
	require.NoError(t, err)
	require.Len(t, references, 1, "one reference is resolved once")

	_, err = externalBaseReferences(write("ARG BASE\nFROM ${BASE}\n"))
	require.ErrorContains(t, err, "does not resolve")
}

// A file edited while the image is being built leaves an entry whose key
// describes the tree before the edit and whose image was built from the tree
// after it. Nothing may be recorded in that case: the false hit it would create
// lands the next time the tree comes back to where the key says it was.
func TestAnEditDuringTheBuildRecordsNothing(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	// The stub edits the context from inside the build, which is the whole point:
	// the edit lands after the identity was taken and before the record is written.
	harness.docker.editDuringBuild(t, filepath.Join(harness.serviceDir, "code", "main.go"), "package main\n\nfunc main() { println(\"raced\") }\n")

	first := harness.build(t)
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	require.NoDirExists(t, filepath.Join(harness.workspaceDir, filepath.FromSlash(imageCacheDir)),
		"a build whose context moved under it records nothing")

	// And the next build is a real build, not a reuse of an image the key
	// misdescribes.
	require.NotEqual(t, first, harness.build(t))
	require.Equal(t, 2, harness.docker.calls(t, "build"))
}

// A service whose module replaces a sibling by filesystem path is built from a
// TREE plan: the agent assembles a context carrying that sibling, because the
// service directory is precisely what does not contain it. The identity is then
// taken over the assembled tree, so an edit to the shared source reaches the key
// through the agent's re-emission — which is the whole of the guarantee, and the
// reason an agent that caches its own assembly would defeat it.
func TestTreeScopeAssembledContextIsHashedAsTheContext(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "modules", "tasks", "code")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "task.go"), []byte("package tasks\n"), 0o644))

	service := filepath.Join(root, "modules", "saas", "services", "api")
	output := filepath.Join(service, "builder")

	// What the agent does on every Build: copy the replaced sibling in beside its
	// Dockerfile and claim the whole destination.
	assemble := func(t *testing.T) (*builderv1.DockerBuildPlan, imageBuildScope) {
		t.Helper()
		require.NoError(t, os.RemoveAll(output))
		require.NoError(t, os.MkdirAll(filepath.Join(output, "vendor", "tasks"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(output, "Dockerfile"), []byte("FROM scratch\nCOPY . /app\n"), 0o644))
		payload, err := os.ReadFile(filepath.Join(shared, "task.go"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(output, "vendor", "tasks", "task.go"), payload, 0o644))
		recipe := &builderv1.DockerBuildRecipe{
			Name: "app", Dockerfile: "Dockerfile", Context: ".",
			Image: "example.test/app:v1", Platforms: []string{"linux/amd64"},
		}
		plan, err := coreservices.BuildDockerBuildPlan(output, []*builderv1.DockerBuildRecipe{recipe})
		require.NoError(t, err)
		require.Equal(t, builderv1.RecipeInventoryScope_RECIPE_INVENTORY_SCOPE_TREE, plan.GetScope())
		contextRoot := recipeContextRoot(service, output, plan)
		require.Equal(t, output, contextRoot, "an assembled tree is the context, not the service directory")
		return plan, imageBuildScope{OutputDir: output, ContextDir: resolvedDir(t.Context(), contextRoot), WorkspaceDir: root}
	}

	key := func(t *testing.T) string {
		t.Helper()
		plan, scope := assemble(t)
		dockerfilePath := filepath.Join(output, "Dockerfile")
		args := []string{"buildx", "build", "-t", "example.test/app:v1", "-f", dockerfilePath, scope.ContextDir}
		identity, err := imageBuildIdentity(t.Context(), plan.GetRecipes()[0], plan, scope, dockerfilePath, "", args, nil, nil)
		require.NoError(t, err)
		return identity.Key
	}

	first := key(t)
	require.Equal(t, first, key(t), "re-assembling the same source keeps the key")
	require.NoError(t, os.WriteFile(filepath.Join(shared, "task.go"), []byte("package tasks\n\nfunc Fixed() {}\n"), 0o644))
	require.NotEqual(t, first, key(t), "an edit to the replaced sibling must move the key")
}

// A service the CLI materialized has its recipe emitted outside its own tree, so
// no archive is ever written into the context and the exclusion has nothing to
// find. The identity must be stable across that, and must not reach into the
// workspace scratch the recipe was emitted to.
func TestMaterializedServiceKeepsAStableIdentity(t *testing.T) {
	workspaceDir := t.TempDir()
	service, serviceDir := materializedService(t, workspaceDir)
	recipeRoot, err := buildRecipeRoot(workspaceDir, "saas", "store", serviceDir)
	require.NoError(t, err)
	require.NotEqual(t, serviceDir, recipeRoot, "a materialized service emits outside its own tree")
	output := filepath.Join(recipeRoot, buildRecipeDir)
	require.NoError(t, os.MkdirAll(output, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(output, "Dockerfile"), []byte("FROM scratch\nCOPY code /app\n"), 0o644))

	scope := imageBuildScope{OutputDir: output, ContextDir: resolvedDir(t.Context(), serviceDir), WorkspaceDir: workspaceDir}
	require.Empty(t, contextExclusions(t.Context(), scope.ContextDir, scope.OutputDir, scope.WorkspaceDir),
		"neither the recipe archive nor the workspace scratch lies inside a materialized service's context")

	key := func(t *testing.T) string {
		t.Helper()
		plan, err := coreservices.SingleImageBuildPlan(output, "example.test/store:v1", []string{"linux/amd64"}, []string{"Dockerfile"})
		require.NoError(t, err)
		dockerfilePath := filepath.Join(output, "Dockerfile")
		identity, err := imageBuildIdentity(t.Context(), plan.GetRecipes()[0], plan, scope, dockerfilePath, "",
			[]string{"buildx", "build", "-t", "example.test/store:v1", "-f", dockerfilePath, scope.ContextDir}, nil, nil)
		require.NoError(t, err)
		return identity.Key
	}

	first := key(t)
	// Recording the archive under the workspace scratch must not perturb it.
	plan, err := coreservices.SingleImageBuildPlan(output, "example.test/store:v1", []string{"linux/amd64"}, []string{"Dockerfile"})
	require.NoError(t, err)
	require.NoError(t, recordBuildRecipe(t.Context(), service, recipeRoot, plan))
	require.DirExists(t, filepath.Join(recipeRoot, buildRecipeArchiveDir, "0.3.5"))
	require.Equal(t, first, key(t))

	// The service's own tree is still an input.
	require.NoError(t, os.WriteFile(filepath.Join(serviceDir, "code", "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
	require.NotEqual(t, first, key(t))
}

// A service emitting two images gets two identities, so one recipe's reuse can
// never stand in for the other's.
func TestTwoRecipesOfOnePlanGetDistinctIdentities(t *testing.T) {
	fixture := newIdentityFixture(t, "FROM scratch\nCOPY code /app\n", "Dockerfile")
	recipes := []*builderv1.DockerBuildRecipe{
		{Name: "api", Dockerfile: "Dockerfile", Context: ".", Image: "example.test/api:v1", Platforms: []string{"linux/amd64"}, Target: "api"},
		{Name: "worker", Dockerfile: "Dockerfile", Context: ".", Image: "example.test/worker:v1", Platforms: []string{"linux/amd64"}, Target: "worker"},
	}
	plan, err := coreservices.BuildEmittedDockerBuildPlan(fixture.output, recipes, []string{"Dockerfile"})
	require.NoError(t, err)

	keys := map[string]string{}
	for _, recipe := range plan.GetRecipes() {
		dockerfilePath := filepath.Join(fixture.output, "Dockerfile")
		args := []string{"buildx", "build", "--target", recipe.GetTarget(), "-t", recipe.GetImage(), "-f", dockerfilePath, fixture.scope.ContextDir}
		identity, err := imageBuildIdentity(t.Context(), recipe, plan, fixture.scope, dockerfilePath, "", args, nil, fixture.mirrors)
		require.NoError(t, err)
		keys[recipe.GetName()] = identity.Key
	}
	require.Len(t, keys, 2)
	require.NotEqual(t, keys["api"], keys["worker"], "two images of one service share a context but not an identity")
}

func (peer *imageCachePeer) imageName() string {
	if peer.image != "" {
		return peer.image
	}
	return "example.test/app:v1"
}

// A released version is built once: a render whose registry already holds this
// service at this version, built from these exact inputs, adopts that image and
// builds nothing, whichever checkout pushed it.
func TestAPublishedVersionFromTheSameInputsIsAdoptedNotRebuilt(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	harness.peer.image = "example.test/app:1.2.3"
	restore := stubPublishedImage(t, "", "")
	harness.build(t)
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	key := harness.key(t)
	require.NoError(t, os.RemoveAll(filepath.Join(harness.workspaceDir, filepath.FromSlash(imageCacheDir))),
		"another checkout: nothing local to reuse")
	restore()
	published := "sha256:" + strings.Repeat("d", 64)
	stubPublishedImage(t, published, key)
	require.Equal(t, published, harness.build(t))
	require.Equal(t, 1, harness.docker.calls(t, "build"), "the published version is adopted, not rebuilt")
}

// An image labelled before builds recorded their input classes carries only the
// aggregate, which cannot say whether its code is this build's. Built from the
// pinned release the CLI materialized, the code is the release's by
// construction, so the image is adopted, not rebuilt over and not refused.
func TestAPublishedVersionLabelledBeforeClassesIsAdoptedFromAPinnedRelease(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	// The clone root is <CODEFLY_HOME>/modules, which holds the service.
	t.Setenv(resources.CodeflyHomeEnv, harness.workspaceDir)
	t.Setenv(modulecache.Env, "")
	harness.peer.image = "example.test/app:1.2.3"
	published := "sha256:" + strings.Repeat("d", 64)
	stubPublishedImage(t, published, "sha256:"+strings.Repeat("e", 64))
	require.Equal(t, published, harness.build(t))
	require.Equal(t, 0, harness.docker.calls(t, "build"))
}

// From a checkout, the same image is not adopted: an edited service whose
// version did not move would otherwise be handed the earlier release's image
// with nothing compared. It is built apart, under its own qualified tag, and
// the release tag is never written.
func TestAPublishedVersionLabelledBeforeClassesIsBuiltApartFromACheckout(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	harness.peer.image = "example.test/app:1.2.3"
	published := "sha256:" + strings.Repeat("d", 64)
	stubRegistry(t, map[string]publishedImage{"example.test/app:1.2.3": {digest: published, labels: map[string]string{buildInputsLabel: "sha256:" + strings.Repeat("e", 64)}}})
	require.NotEqual(t, published, harness.build(t), "the release's image is not adopted from a checkout")
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	args := harness.docker.buildArgs(t)
	require.Regexp(t, qualifiedTag, args[0])
	require.NotContains(t, args[0], "-t example.test/app:1.2.3 ", "the release tag is never written")
}

// An image published before builds recorded their inputs proves nothing either
// way: it is built again — apart from it, never over the release tag.
func TestAPublishedVersionWithNoInputRecordIsBuiltApart(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	harness.peer.image = "example.test/app:1.2.3"
	stubRegistry(t, map[string]publishedImage{"example.test/app:1.2.3": {digest: "sha256:" + strings.Repeat("d", 64)}})
	harness.build(t)
	require.Equal(t, 1, harness.docker.calls(t, "build"))
	args := harness.docker.buildArgs(t)
	require.Regexp(t, qualifiedTag, args[0])
	require.NotContains(t, args[0], "-t example.test/app:1.2.3 ", "the release tag is never written")
}

// --rebuild builds again, and still never over a release tag the registry
// holds; with nothing published under it, it builds the release as before.
func TestARebuildOfAPublishedReleaseIsBuiltApart(t *testing.T) {
	harness := newImageCacheHarness(t, true, true)
	harness.peer.image = "example.test/app:1.2.3"
	harness.rebuild = true
	stubRegistry(t, nil)
	harness.build(t)
	require.Contains(t, harness.docker.buildArgs(t)[0], "-t example.test/app:1.2.3 ", "an unpublished release is built under its tag")

	stubRegistry(t, map[string]publishedImage{"example.test/app:1.2.3": {digest: "sha256:" + strings.Repeat("d", 64)}})
	harness.build(t)
	args := harness.docker.buildArgs(t)
	last := args[len(args)-1]
	require.Regexp(t, qualifiedTag, last)
	require.NotContains(t, last, "-t example.test/app:1.2.3 ", "a rebuild never writes a published release tag")
}

func TestBuildInputsAreReadFromEveryPlatform(t *testing.T) {
	key := "sha256:" + strings.Repeat("a", 64)
	single := []byte(`{"config":{"Labels":{"` + buildInputsLabel + `":"` + key + `"}}}`)
	require.Equal(t, key, buildLabelsFromImageConfig(single)[buildInputsLabel])
	both := []byte(`{"linux/amd64":{"config":{"Labels":{"` + buildInputsLabel + `":"` + key + `"}}},"linux/arm64":{"config":{"Labels":{"` + buildInputsLabel + `":"` + key + `"}}}}`)
	require.Equal(t, key, buildLabelsFromImageConfig(both)[buildInputsLabel])
	disagree := []byte(`{"linux/amd64":{"config":{"Labels":{"` + buildInputsLabel + `":"` + key + `"}}},"linux/arm64":{"config":{"Labels":{}}}}`)
	require.Equal(t, "", buildLabelsFromImageConfig(disagree)[buildInputsLabel], "platforms that disagree prove nothing")
	require.Equal(t, []string{"buildx", "build", "--label", buildInputsLabel + "=" + key, "--push", "."},
		withBuildInputsLabel([]string{"buildx", "build", "--push", "."}, imageIdentity{Key: key}))
	classes := &buildClasses{Code: "sha256:c", Recipe: "sha256:r", Bases: "sha256:b"}
	require.Equal(t, []string{"buildx", "build", "--label", buildInputsLabel + "=" + key,
		"--label", buildCodeLabel + "=sha256:c", "--label", buildRecipeLabel + "=sha256:r", "--label", buildBasesLabel + "=sha256:b", "."},
		withBuildInputsLabel([]string{"buildx", "build", "."}, imageIdentity{Key: key, Classes: classes}))
	labelled := []byte(`{"config":{"Labels":{"` + buildCodeLabel + `":"sha256:c","` + buildBasesLabel + `":"sha256:b"}}}`)
	require.Equal(t, map[string]string{buildCodeLabel: "sha256:c", buildBasesLabel: "sha256:b"}, buildLabelsFromImageConfig(labelled))
}

// stubPublishedImage makes the registry answer that the reference exists at
// digest (empty: it does not) and records inputs (empty: none). It returns a
// restore for a test that needs the real seams back mid-way.
func stubPublishedImage(t *testing.T, digest, inputs string) func() {
	t.Helper()
	previousDigest, previousInputs := resolveImageManifestDigest, resolveImageBuildLabels
	restore := func() { resolveImageManifestDigest, resolveImageBuildLabels = previousDigest, previousInputs }
	t.Cleanup(restore)
	resolveImageManifestDigest = func(ctx context.Context, reference, builder string) (string, error) {
		if strings.HasSuffix(reference, ":1.2.3") {
			if digest == "" {
				return "", fmt.Errorf("%w: not published", errImageNotFound)
			}
			return digest, nil
		}
		return previousDigest(ctx, reference, builder)
	}
	resolveImageBuildLabels = func(context.Context, string, string) (map[string]string, error) {
		return map[string]string{buildInputsLabel: inputs}, nil
	}
	return restore
}

// run takes the two phases a snapshot takes — Plan for every service, then Build —
// and returns the first refusal, so a test can assert one.
func (harness *imageCacheHarness) run(ctx context.Context, instance *services.Instance, world *World) (*Builder, error) {
	build, err := NewBuilder(ctx, instance, world)
	if err != nil {
		return nil, err
	}
	if _, err = build.Plan(ctx); err != nil {
		return build, err
	}
	_, err = build.Build(ctx)
	return build, err
}

// tryBuild is build for a test that expects a refusal: the same world, the error
// returned rather than required away.
func (harness *imageCacheHarness) tryBuild(ctx context.Context, t *testing.T) error {
	t.Helper()
	workspace, service := harness.composition(t)
	instance := &services.Instance{Service: service, Identity: &resources.ServiceIdentity{Name: "api", Module: "saas"}}
	instance.Builder = &services.BuilderInstance{Instance: instance, Builder: harness.client}
	world := &World{Workspace: workspace, Env: harness.env, Push: harness.push, CaptureImageDigest: harness.push && !harness.noCapture, BuildxBuilder: "stub"}
	prefetch := newGoModulePrefetch()
	prefetch.run = harness.goRun()
	world.goModulePrefetch = prefetch
	t.Cleanup(func() { require.NoError(t, prefetch.Close()) })
	_, err := harness.run(ctx, instance, world)
	return err
}

// goRun is the prefetch's go tool for a harness build: it records each call
// and the go.mod the call reads.
func (harness *imageCacheHarness) goRun() func(context.Context, string, []string, ...string) error {
	record := recordingGo(&harness.goCalls, nil)
	return func(ctx context.Context, dir string, env []string, args ...string) error {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			harness.goMods = append(harness.goMods, string(data))
		}
		return record(ctx, dir, env, args...)
	}
}
