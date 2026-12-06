package platform

import (
	"testing"

	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func TestPlatformURLUsesTheSelectedServiceOrGateway(t *testing.T) {
	t.Chdir(t.TempDir())
	key := resources.WorkspaceConfigurationPrefix + "__PLATFORM__WORKSPACE_URL"
	t.Setenv("GATEWAY", "")
	t.Setenv(key, "https://direct.example:9443")
	client, err := NewClient(t.Context())
	require.NoError(t, err)
	address, err := client.resolveURL(t.Context(), "platform/workspace")
	require.NoError(t, err)
	require.Equal(t, "https://direct.example:9443", address)
	t.Setenv(key, "")
	_, err = client.resolveURL(t.Context(), "platform/workspace")
	require.Error(t, err)
	t.Setenv("GATEWAY", "1")
	t.Setenv(resources.WorkspaceConfigurationPrefix+"__PLATFORM__GATEWAY_URL", "https://gateway.example")
	address, err = client.resolveURL(t.Context(), "platform/workspace")
	require.NoError(t, err)
	require.Equal(t, "https://gateway.example/platform/workspace", address)
	t.Setenv(resources.WorkspaceConfigurationPrefix+"__PLATFORM__GATEWAY_URL", "")
	_, err = client.resolveURL(t.Context(), "platform/workspace")
	require.Error(t, err)
}
