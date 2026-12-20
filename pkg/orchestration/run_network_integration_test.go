//go:build integration

package orchestration

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/stretchr/testify/require"
)

const runNetworkImage = "mirror.gcr.io/library/alpine:3.21"

func createTestNetwork(t *testing.T, owned bool) string {
	t.Helper()
	name := fmt.Sprintf("codefly-run-network-test-%d", time.Now().UnixNano())
	args := []string{"network", "create"}
	if owned {
		args = append(args, "--label", dockerrun.LabelCodeflyOwner+"=true", "--label", dockerrun.LabelCodeflyName+"="+name)
	}
	output, err := exec.Command("docker", append(args, name)...).CombinedOutput()
	require.NoError(t, err, "%s", output)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", name).Run() })
	return name
}

func networkExists(name string) bool {
	return exec.Command("docker", "network", "inspect", name).Run() == nil
}

// Against the real engine: a failed run removes the network its removed
// containers left empty, and only one codefly created — never one another
// container still uses, nor one it does not own.
func TestRemoveRunNetworkAgainstTheEngine(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()

	empty := createTestNetwork(t, true)
	removed, err := removeRunNetwork(ctx, empty)
	require.NoError(t, err)
	require.True(t, removed)
	require.False(t, networkExists(empty), "the empty codefly network is removed")

	foreign := createTestNetwork(t, false)
	removed, err = removeRunNetwork(ctx, foreign)
	require.NoError(t, err)
	require.False(t, removed)
	require.True(t, networkExists(foreign), "a network codefly did not create is kept")

	shared := createTestNetwork(t, true)
	output, err := exec.Command("docker", "run", "--detach", "--rm", "--network", shared, runNetworkImage, "sleep", "60").CombinedOutput()
	require.NoError(t, err, "%s", output)
	id := strings.TrimSpace(string(output))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", id).Run() })
	removed, err = removeRunNetwork(ctx, shared)
	require.NoError(t, err)
	require.False(t, removed)
	require.True(t, networkExists(shared), "a network another container still uses is kept")

	// The engine's inspect lists only running endpoints; a stopped container
	// still needs its network to start again.
	stopped := createTestNetwork(t, true)
	output, err = exec.Command("docker", "create", "--network", stopped, runNetworkImage, "true").CombinedOutput()
	require.NoError(t, err, "%s", output)
	created := strings.TrimSpace(string(output))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", created).Run() })
	removed, err = removeRunNetwork(ctx, stopped)
	require.NoError(t, err)
	require.False(t, removed)
	require.True(t, networkExists(stopped), "a network a stopped container is attached to is kept")

	removed, err = removeRunNetwork(ctx, "codefly-run-network-test-absent")
	require.NoError(t, err)
	require.False(t, removed)
}

func TestRecoverUnusedNetworkAgainstTheEngine(t *testing.T) {
	requireDocker(t)
	ctx := context.Background()
	for label, owned := range map[string]bool{"foreign": false, "owned": true} {
		t.Run(label, func(t *testing.T) {
			name := createTestNetwork(t, owned)
			out, err := exec.Command("docker", "network", "inspect", "--format", "{{.Id}}", name).Output()
			require.NoError(t, err)
			id := strings.TrimSpace(string(out))
			eligible, err := RecoverUnusedNetwork(ctx, id, false)
			require.NoError(t, err)
			require.Equal(t, owned, eligible)
			require.True(t, networkExists(name))
			removed, err := RecoverUnusedNetwork(ctx, id, true)
			require.NoError(t, err)
			require.Equal(t, owned, removed)
			require.Equal(t, !owned, networkExists(name))
		})
	}
}

// Simulate interruption after the agent and its containers have disappeared.
// Permanent cleanup must still find the bridge without sweeping a neighbor.
func TestClearRunDockerAfterAgentExit(t *testing.T) {
	requireDocker(t)
	dir := t.TempDir()
	create := func(scope string) string {
		t.Helper()
		id, ns, err := containerRecoveryLabelsFor(dir, scope)
		require.NoError(t, err)
		name := fmt.Sprintf("codefly-run-network-test-%d", time.Now().UnixNano())
		out, err := exec.Command("docker", "network", "create", "--label", dockerrun.LabelCodeflyOwner+"=true", "--label", dockerrun.LabelCodeflyName+"="+name, "--label", dockerrun.LabelCodeflyRecoveryScope+"="+id, "--label", dockerrun.LabelCodeflyRecoveryNamespace+"="+ns, name).CombinedOutput()
		require.NoError(t, err, "%s", out)
		t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", name).Run() })
		return name
	}
	abandoned := create("left")
	neighbor := create("right")
	// Use the image prepared by control-integration for both containers.
	// Keep Docker diagnostics separate from the ID used for cleanup.
	createStopped := func(options ...string) string {
		t.Helper()
		args := append([]string{"create", "--network", abandoned}, options...)
		cmd := exec.Command("docker", append(args, runNetworkImage, "true")...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		require.NoError(t, err, "%s", stderr.String())
		return strings.TrimSpace(string(out))
	}
	// Docker's network filter can miss this configuration before first start.
	// The container belongs to another caller, so it and the bridge survive.
	stopped := createStopped()
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", stopped).Run() })
	scope, namespace, err := containerRecoveryLabelsFor(dir, "left")
	require.NoError(t, err)
	volume := fmt.Sprintf("codefly-run-data-test-%d", time.Now().UnixNano())
	require.NoError(t, exec.Command("docker", "volume", "create", volume).Run())
	t.Cleanup(func() { _ = exec.Command("docker", "volume", "rm", volume).Run() })
	owned := createStopped("--mount", "type=volume,source="+volume+",target=/data",
		"--label", dockerrun.LabelCodeflyOwner+"=true",
		"--label", dockerrun.LabelCodeflyRecoveryScope+"="+scope,
		"--label", dockerrun.LabelCodeflyRecoveryNamespace+"="+namespace)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", owned).Run() })
	require.NoError(t, ClearRunDocker(t.Context(), dir, "left"))
	require.Error(t, exec.Command("docker", "container", "inspect", owned).Run())
	require.NoError(t, exec.Command("docker", "volume", "inspect", volume).Run())
	require.True(t, networkExists(abandoned))
	require.NoError(t, exec.Command("docker", "rm", stopped).Run())
	require.NoError(t, ClearRunDocker(t.Context(), dir, "left"))
	require.False(t, networkExists(abandoned))
	require.True(t, networkExists(neighbor))
	require.NoError(t, ClearRunDocker(t.Context(), dir, "left"))
}
