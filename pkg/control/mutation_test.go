package control

import (
	"context"
	"strings"
	"testing"

	"github.com/codefly-dev/cli/pkg/gitops"
	"github.com/codefly-dev/cli/pkg/internal/mutationauthority"
)

func TestConfigureMutationAuthorityRejectsUnknownMode(t *testing.T) {
	if err := New().ConfigureMutationAuthority(context.Background(), AuthorityConfig{Mode: "bogus"}); err == nil {
		t.Error("expected unknown authority mode to be rejected")
	}
}

func TestPrepareMutationValidatesPayload(t *testing.T) {
	ctx := context.Background()
	p := New()
	if _, err := p.PrepareMutation(ctx, Mutation{Kind: MutationFile, Payload: "not an edit"}); err == nil {
		t.Error("file mutation with non-Edit payload should fail at prepare")
	}
	if _, err := p.PrepareMutation(ctx, Mutation{Kind: MutationDeploy, Payload: 42}); err == nil {
		t.Error("deploy mutation with non-DeployRequest payload should fail at prepare")
	}
	if _, err := p.PrepareMutation(ctx, Mutation{Kind: MutationGitOpsPublish, Payload: 42}); err == nil {
		t.Error("gitops publish mutation with invalid payload should fail at prepare")
	}
}

func TestPreparedGitOpsPublicationDispatchesAndConsumesAuthority(t *testing.T) {
	t.Chdir(writeWorkspace(t))
	ctx := context.Background()
	p := New()
	if err := p.ConfigureMutationAuthority(ctx, AuthorityConfig{Mode: AuthorityPrepared}); err != nil {
		t.Fatal(err)
	}
	token, err := p.PrepareMutation(ctx, Mutation{
		Kind: MutationGitOpsPublish,
		Payload: gitops.PublishMutation{
			Request: gitops.PublishRequest{Module: "backend", Environment: "production"},
			PlanID:  "sha256:inspected",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApplyPreparedMutation(ctx, token); err == nil {
		t.Fatal("publication without workspace.gitops unexpectedly succeeded")
	}
	// Consumed, and refused for that: with no gitops configuration a second
	// publication would fail anyway, so any error would not show it.
	if _, err := p.ApplyPreparedMutation(ctx, token); err == nil || !strings.Contains(err.Error(), "already-consumed") {
		t.Fatalf("second apply = %v, want the consumed-authority refusal", err)
	}
}

func TestPreparedFileMutationAppliesOnceThenIsConsumed(t *testing.T) {
	t.Chdir(writeWorkspace(t))
	ctx := context.Background()
	p := New()

	if err := p.WriteFile(ctx, fixtureFile, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	token, err := p.PrepareMutation(ctx, Mutation{
		Kind:    MutationFile,
		Payload: Edit{Path: fixtureFile, OldText: "hi", NewText: "bye"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// First apply performs the edit.
	if _, err := p.ApplyPreparedMutation(ctx, token); err != nil {
		t.Fatal(err)
	}
	data, _ := p.ReadFile(ctx, fixtureFile)
	if string(data) != "bye" {
		t.Errorf("after prepared edit = %q, want bye", data)
	}

	// The token is single-use. Put the original text back first: with "hi"
	// gone the edit could not match again, and that failure would pass for
	// the refusal. Refused as consumed, the file stays as it is.
	if err := p.WriteFile(ctx, fixtureFile, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApplyPreparedMutation(ctx, token); err == nil || !strings.Contains(err.Error(), "already-consumed") {
		t.Errorf("second apply = %v, want the consumed-token refusal", err)
	}
	if data, _ := p.ReadFile(ctx, fixtureFile); string(data) != "hi" {
		t.Errorf("a consumed token edited the file again: %q", data)
	}
}

func TestApplyUnknownTokenFails(t *testing.T) {
	if _, err := New().ApplyPreparedMutation(context.Background(), PreparedMutation{Token: "deadbeef"}); err == nil {
		t.Error("applying an unknown token should fail")
	}
}

func TestExecuteDeployMutationReturnsDeploymentEvidence(t *testing.T) {
	want := DeployResult{
		Succeeded: true,
		RenderedTrees: []RenderedTree{{
			Module:    "backend",
			Service:   "api",
			Digest:    "sha256:rendered",
			Manifests: "kind: Deployment\n",
		}},
	}
	executor := mutationExecutorStub{deployResult: want}

	result, err := executeMutation(context.Background(), executor, Mutation{
		Kind:    MutationDeploy,
		Payload: DeployRequest{Service: "backend/api"},
	}, mutationauthority.NewPreparedPermit())

	if err != nil {
		t.Fatal(err)
	}
	if result.Deploy == nil {
		t.Fatal("prepared deploy returned no deployment result")
	}
	if result.Deploy.RenderedTrees[0].Digest != want.RenderedTrees[0].Digest {
		t.Fatalf("prepared deploy digest = %q, want %q", result.Deploy.RenderedTrees[0].Digest, want.RenderedTrees[0].Digest)
	}
}

func TestDeployRefusedUnderPreparedAuthority(t *testing.T) {
	// An empty directory: were the refusal ever lost, the Deploy below finds no
	// workspace to deploy instead of whatever surrounds the test.
	t.Chdir(t.TempDir())
	ctx := context.Background()
	p := New()
	t.Cleanup(func() { _ = p.Close() })
	if err := p.ConfigureMutationAuthority(ctx, AuthorityConfig{Mode: AuthorityPrepared}); err != nil {
		t.Fatal(err)
	}
	// A direct Deploy is refused before any flow work under prepared
	// authority, and for that reason: an unloadable workspace fails too, and
	// would pass for the refusal.
	_, err := p.Deploy(ctx, &DeployRequest{Service: "backend/api"})
	if err == nil || !strings.Contains(err.Error(), "deploy requires preparation under prepared authority") {
		t.Fatalf("direct Deploy under prepared authority = %v, want the preparation refusal", err)
	}

	// The same call under open authority gets past the gate and fails on the
	// missing workspace, so the refusal above is the gate's and not this
	// directory's.
	open := New()
	t.Cleanup(func() { _ = open.Close() })
	_, err = open.Deploy(ctx, &DeployRequest{Service: "backend/api", DryRun: true})
	if err == nil || strings.Contains(err.Error(), "requires preparation") {
		t.Fatalf("direct dry-run Deploy under open authority = %v, want it past the gate and failing on the empty directory", err)
	}
}

type mutationExecutorStub struct {
	deployResult DeployResult
}

func (mutationExecutorStub) runEdit(context.Context, Edit) error {
	return nil
}

func (s mutationExecutorStub) runDeploy(context.Context, *DeployRequest) (DeployResult, error) {
	return s.deployResult, nil
}

func (mutationExecutorStub) publishGitOps(context.Context, *gitops.PublishMutation, mutationauthority.PreparedPermit) (gitops.PublishResult, error) {
	return gitops.PublishResult{}, nil
}

func (mutationExecutorStub) rollbackGitOps(context.Context, *gitops.RollbackMutation, mutationauthority.PreparedPermit) (gitops.PublishResult, error) {
	return gitops.PublishResult{}, nil
}
