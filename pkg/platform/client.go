package platform

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"os"
	"path/filepath"
	"strings"

	codefly "github.com/codefly-dev/sdk-go"

	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/wool"
)

type Client struct{}

func LoadToken(_ context.Context, workspace *resources.Workspace) (string, error) {
	// Load from environment variable first
	token := os.Getenv("CODEFLY_TOKEN")
	if token != "" {
		return token, nil
	}
	// Load from file
	tokenBytes, err := os.ReadFile(filepath.Join(workspace.Dir(), ".token"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(tokenBytes)), nil
}

func GetClient() *Client {
	return platformClient
}

// URL returns the service base URL, or an empty string if the composition has
// no such endpoint. Platform operations use resolveURL to propagate the error.
func (c *Client) URL(unique string) string {
	address, _ := c.resolveURL(context.Background(), unique)
	return address
}

func (c *Client) resolveURL(ctx context.Context, unique string) (string, error) {
	query := codefly.For(ctx)
	if os.Getenv("GATEWAY") != "" {
		gateway, err := query.WorkspaceConfiguration("platform", "gateway-url")
		if err != nil {
			return "", fmt.Errorf("resolve platform/gateway-url: %w", err)
		}
		return strings.TrimRight(gateway, "/") + "/" + unique, nil
	}
	address, err := query.WorkspaceConfiguration("platform", "workspace-url")
	if err != nil {
		return "", fmt.Errorf("resolve platform/workspace-url: %w", err)
	}
	return strings.TrimRight(address, "/"), nil
}

func (c *Client) post(ctx context.Context, service, operation, actor, payload string) error {
	address, err := c.resolveURL(ctx, service)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address+"/"+operation, strings.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set(wool.Header(wool.UserAuthIDKey), actor)
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %s", resp.Status)
	}
	return nil
}

func InitClient(ctx context.Context) error {
	w := wool.Get(ctx).In("InitClient")
	client, err := NewClient(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot create platform service")
	}
	platformClient = client
	return nil
}

func NewClient(_ context.Context) (*Client, error) {
	client := &Client{}
	return client, nil
}

var platformClient *Client
