package platform

import (
	"context"
	"fmt"

	"github.com/codefly-dev/core/architecture"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/wool"
	"google.golang.org/protobuf/encoding/protojson"
)

func UpdateWorkspace(ctx context.Context, workspace *resources.Workspace) error {
	w := wool.Get(ctx).In("UpdateWorkspace")
	w.Info("updating workspace", wool.Field("workspace", workspace))

	proto, err := architecture.LoadWorkspace(ctx, workspace)
	if err != nil {
		return w.Wrapf(err, "cannot serialize workspace")
	}
	json, err := protojson.Marshal(proto)
	if err != nil {
		return w.Wrapf(err, "cannot serialize workspace")
	}
	payload := fmt.Sprintf(`{"workspace": %s}`, string(json))

	if err := GetClient().post(ctx, "workspace/workspace", "workspace", "test-auth-id", payload); err != nil {
		return w.Wrapf(err, "cannot update workspace")
	}
	return nil
}
