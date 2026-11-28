package orchestration

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// ClearRunDocker releases the Docker resources of an explicitly ended run.
// Volumes and bind mounts remain available when the same scope starts again.
func ClearRunDocker(ctx context.Context, dir, namingScope string) error {
	if namingScope == "" {
		return errors.New("empty Docker naming scope")
	}
	scope, namespace, err := containerRecoveryLabelsFor(dir, namingScope)
	if err != nil {
		return err
	}
	if scope == "" || namespace == "" {
		return errors.New("cannot establish scoped Docker ownership")
	}
	cli, err := dockerrun.NewClient()
	if err != nil {
		return err
	}
	defer cli.Close()
	filters := scopedDockerFilters(scope, namespace)
	ids, err := scopedNetworkIDs(ctx, cli, filters)
	if err != nil {
		return err
	}
	containers, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return err
	}
	var failures []error
containersLoop:
	for i := range containers.Items {
		c := &containers.Items[i]
		if c.Labels[dockerrun.LabelCodeflyOwner] != ownedLabel ||
			c.Labels[dockerrun.LabelCodeflyRecoveryScope] != scope ||
			c.Labels[dockerrun.LabelCodeflyRecoveryNamespace] != namespace ||
			c.Labels[dockerrun.LabelCodeflyInvocation] != "" {
			continue
		}
		// Older agents label the containers but only put owner/name on their
		// bridges. Capture those exact IDs before the containers disappear.
		for _, name := range userNetworks(c) {
			ep := c.NetworkSettings.Networks[name]
			if ep != nil && ep.NetworkID != "" {
				ids[ep.NetworkID] = true
				continue
			}
			// A stopped or never-started container may retain only the name.
			inspected, inspectErr := cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
			if inspectErr == nil {
				ids[inspected.Network.ID] = true
			} else if !errdefs.IsNotFound(inspectErr) {
				failures = append(failures, fmt.Errorf("inspect network %s: %w", name, inspectErr))
				continue containersLoop // retain the attachment evidence for retry
			}
		}
		if _, removeErr := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); removeErr != nil && !errdefs.IsNotFound(removeErr) {
			failures = append(failures, fmt.Errorf("remove container %s: %w", c.ID, removeErr))
		}
	}
	_, err = removeScopedNetworks(ctx, ids, scope, namespace)
	return errors.Join(append(failures, err)...)
}

func scopedDockerFilters(scope, namespace string) client.Filters {
	return client.Filters{}.Add("label", dockerrun.LabelCodeflyOwner+"=true",
		dockerrun.LabelCodeflyRecoveryScope+"="+scope,
		dockerrun.LabelCodeflyRecoveryNamespace+"="+namespace)
}

func scopedNetworkIDs(ctx context.Context, cli *client.Client, filters client.Filters) (map[string]bool, error) {
	networks, err := cli.NetworkList(ctx, client.NetworkListOptions{Filters: filters})
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for i := range networks.Items {
		ids[networks.Items[i].ID] = true
	}
	return ids, nil
}

func removeScopedNetworks(ctx context.Context, ids map[string]bool, scope, namespace string) ([]string, error) {
	var removed []string
	var failures []error
	for id := range ids {
		gone, err := inspectUnusedNetwork(ctx, id, true, true, scope, namespace)
		if err != nil {
			failures = append(failures, fmt.Errorf("remove network %s: %w", id, err))
		} else if gone {
			removed = append(removed, id)
		}
	}
	return removed, errors.Join(failures...)
}

// A disposable scope is unique to this invocation. Find even networks whose
// containers disappeared before the flow could observe their attachments.
var reclaimDisposableNetworks = func(ctx context.Context, scope, namespace string) ([]string, error) {
	cli, err := dockerrun.NewClient()
	if err != nil {
		return nil, ctx.Err()
	}
	defer cli.Close()
	// As in Core's disposable-container sweep, a host without a reachable
	// Docker engine has no Docker resources to reclaim.
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err = cli.Ping(probe, client.PingOptions{}); err != nil {
		return nil, ctx.Err()
	}
	ids, err := scopedNetworkIDs(ctx, cli, scopedDockerFilters(scope, namespace))
	if err != nil {
		return nil, err
	}
	return removeScopedNetworks(ctx, ids, scope, namespace)
}
