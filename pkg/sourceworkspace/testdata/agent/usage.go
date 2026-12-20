package main

import (
	"context"
	"os"
	"path/filepath"

	"github.com/codefly-dev/core/agents"
	"github.com/codefly-dev/core/agents/contract"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	agentv1 "github.com/codefly-dev/core/generated/go/codefly/services/agent/v1"
	codev1 "github.com/codefly-dev/core/generated/go/codefly/services/code/v1"
	"github.com/codefly-dev/core/resources"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type usageAgent struct {
	agentv1.UnimplementedAgentServer
	usage string
}

func (a *usageAgent) GetAgentInformation(context.Context, *agentv1.AgentInformationRequest) (*agentv1.AgentInformation, error) {
	return &agentv1.AgentInformation{Contract: contract.Current(), UsageContract: a.usage}, nil
}

type usageCode struct {
	codev1.UnimplementedCodeServer
}

func (*usageCode) Execute(_ context.Context, _ *codev1.CodeRequest) (*codev1.CodeResponse, error) {
	switch os.Getenv("TEST_SOURCE_USAGE_CODE") {
	case "unsupported":
		return &codev1.CodeResponse{Failure: &basev1.Failure{Code: basev1.FailureCode_FAILURE_CODE_UNSUPPORTED_OPERATION, Message: "no semantic analyzer"}}, nil
	case "denied":
		return nil, status.Error(codes.PermissionDenied, "inspection denied")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv(agents.WorkDirEnvironment), resources.ServiceConfigurationName)); err != nil {
		return nil, err
	}
	return &codev1.CodeResponse{Result: &codev1.CodeResponse_GetSemanticIndex{
		GetSemanticIndex: &basev1.SemanticIndex{State: basev1.SemanticIndexState_SEMANTIC_INDEX_STATE_COMPLETE},
	}}, nil
}
