package platform

import (
	"context"
	"fmt"

	"github.com/codefly-dev/cli/pkg/deployments"
	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/internal/selectionguard"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/sdk"
	"github.com/codefly-dev/core/wool"
	"google.golang.org/protobuf/encoding/protojson"
)

type Deployment struct {
	Service    *resources.Service
	OutputPath string
	ModuleRoot string
}

type DeploymentManager struct {
	env         *environments.Environment
	workspace   *resources.Workspace
	deployments []Deployment
}

func NewDeploymentManager(_ context.Context, workspace *resources.Workspace, env *environments.Environment) *DeploymentManager {
	return &DeploymentManager{workspace: workspace, env: env}
}

func (d *DeploymentManager) Handle(ctx context.Context, service *resources.Service, module *resources.Module, deploy *builderv1.DeploymentOutput) error {
	if err := selectionguard.RejectUnboundExecution(d.workspace.Dir(), module.Dir()); err != nil {
		return err
	}
	w := wool.Get(ctx).In("Builder")
	switch v := deploy.Kind.(type) {
	case *builderv1.DeploymentOutput_Kubernetes:
		if v.Kubernetes.Kind == builderv1.KubernetesDeploymentOutput_KUSTOMIZE {
			d.deployments = append(d.deployments, Deployment{
				Service:    service,
				OutputPath: deployments.KustomizeDir(ctx, d.workspace, module, service, d.env),
				ModuleRoot: module.Dir(),
			})
		}
	default:
		return w.NewError("unsupported deployment kind %T", deploy.Kind)
	}

	return nil
}

var _ deployments.Manager = &DeploymentManager{}

func (d *DeploymentManager) Deploy(ctx context.Context, workspace *resources.Workspace) error {
	for _, deploy := range d.deployments {
		if err := selectionguard.RejectUnboundExecution(workspace.Dir(), deploy.ModuleRoot); err != nil {
			return err
		}
	}
	w := wool.Get(ctx).In("UpdateWorkspace")
	w.Info("deploying workspace", wool.Field("workspace", workspace))

	for _, deploy := range d.deployments {
		if err := selectionguard.RejectUnboundExecution(workspace.Dir(), deploy.ModuleRoot); err != nil {
			return err
		}
		proto, err := sdk.SerializeDirectory(deploy.OutputPath, []string{".yaml"})
		if err != nil {
			return w.Wrapf(err, "cannot serialize workspace")
		}
		json, err := protojson.Marshal(proto)
		if err != nil {
			return w.Wrapf(err, "cannot serialize workspace")
		}
		payload := fmt.Sprintf(`{"directory": %s}`, string(json))
		if err := GetClient().post(ctx, "platform/workspace", "deploy", "primary", payload); err != nil {
			return w.Wrapf(err, "cannot deploy workspace")
		}
	}
	return nil
}
