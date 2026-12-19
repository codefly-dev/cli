package gitops

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	solutionhost "github.com/codefly-dev/authority/libraries/solutionhost/go"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func singlePRWorkspace(t *testing.T) (*resources.Workspace, string, PublishRequest) {
	t.Helper()
	remote := createBareRepository(t)
	configureSSHSigning(t)
	const repository = "https://github.com/codefly-test/manifests.git"
	signer := &fakeSigner{nonce: true}
	workspace := writeCellWorkspace(t,
		[3]string{resources.WorkspaceConfigurationName, `    managed-services:
      billing/ledger:
        kind: external
        external-name: ledger.example.test
        port: 5432
        egress-cidrs: [203.0.113.0/24]
`, ""},
		[3]string{resources.WorkspaceConfigurationName, "delivery: billing/ledger/http", "delivery: billing/ledger/http\n      release:\n        key_id: " + signer.KeyID() + "\ngitops:\n  repo-url: " + repository + "\n  branch: main\n  path: deployments"})
	n, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	require.NoError(t, err)
	t.Setenv("GIT_CONFIG_COUNT", strconv.Itoa(n+1))
	t.Setenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", n), "url.file://"+remote+".insteadOf")
	t.Setenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", n), repository)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	env := selectedEnvironment(t, workspace, "staging")
	for _, item := range []struct{ name, service string }{{"shop", "api"}, {"billing", "ledger"}} {
		name, service := item.name, item.service
		renderCellTreeFrom(t, &RenderOptions{
			Destination: moduleRenderDestination(workspace, "staging", name), Module: name, Environment: "staging",
			Namespace: "acme-" + name, AppProject: "acme-staging", Promotable: true, OwnedPath: "deployments/modules/" + name,
			Workspace: "acme", Host: env.Host, Target: env, Units: unitsWithPorts(name, service),
			Package: &InventoryPackage{ID: "acme/" + name, Version: "1.2.0"},
			Instance: &ModuleInstance{Kind: solutionhost.KindModule, Name: name, Package: "acme/" + name, Version: "1.2.0",
				Identities: []IdentityWorkload{{Service: service, Path: "services/" + service}}, Authority: &solutionhost.Authority{Principal: name}},
		}, service, "staging", strings.ReplaceAll(cellDeployment, "serviceAccountName: api", "serviceAccountName: "+service))
	}
	renderedCell(t, context.Background(), workspace, selectedEnvironment(t, workspace, "staging"))
	return workspace, remote, PublishRequest{SinglePR: true, Module: "billing", Environment: "staging", PromotionBranch: "review/complete", Signer: signer}
}

func TestSinglePRStagesOneCompleteReviewAndNeverMerges(t *testing.T) {
	ctx := context.Background()
	workspace, remote, req := singlePRWorkspace(t)
	plan, err := PlanPublish(ctx, workspace, &req)
	require.NoError(t, err)
	require.Len(t, plan.Members, 2)
	for _, m := range plan.Members {
		require.NotNil(t, m.Delivery)
		require.True(t, m.Delivery.Signed)
	}
	require.Equal(t, "shop", plan.Members[0].Module)
	require.Equal(t, "billing", plan.Members[1].Module)
	require.Contains(t, plan.Changed, "deployments/cells/staging/cell.yaml")
	requireCompleteReview(t, workspace, remote, req, plan)
}

func requireCompleteReview(t *testing.T, workspace *resources.Workspace, remote string, req PublishRequest, plan PublishPlan) {
	t.Helper()
	ctx := context.Background()
	signed := req.Signer.(*fakeSigner).signed
	require.Positive(t, signed)
	var created atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls"):
			fmt.Fprint(w, "[]")
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pulls"):
			created.Add(1)
			fmt.Fprint(w, `{"number":12}`)
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls/12"):
			commit, err := gitCommand(ctx, remote, "rev-parse", req.PromotionBranch)
			if err != nil {
				http.Error(w, "no promotion", 500)
				return
			}
			fmt.Fprintf(w, `{"number":12,"html_url":"https://github.com/codefly-test/manifests/pull/12","base":{"ref":"main"},"head":{"sha":%q}}`, commit)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, 400)
		}
	}))
	defer server.Close()
	t.Setenv("GITHUB_TOKEN", "fixture")
	t.Setenv("GITHUB_API_URL", server.URL)
	result, err := Publish(ctx, workspace, &PublishMutation{Request: req, PlanID: plan.ID, Carriers: plan.Carriers}, preparedPermit)
	require.NoError(t, err)
	require.Equal(t, int32(1), created.Load())
	require.Equal(t, signed, req.Signer.(*fakeSigner).signed, "apply must reuse the inspected carriers")
	require.False(t, result.Promoted)
	main, err := gitCommand(ctx, remote, "rev-parse", "main")
	require.NoError(t, err)
	require.Equal(t, plan.BaseRevision, main)
	for _, m := range plan.Members {
		tip, err := gitCommand(ctx, remote, "rev-parse", serviceSnapshotBranch(m.Module, req.Environment))
		require.NoError(t, err)
		require.Equal(t, m.SnapshotRevision, tip)
		_, err = gitCommand(ctx, remote, "cat-file", "-e", result.Commit+":deployments/modules/"+m.Module+"/"+InventoryFilename)
		require.NoError(t, err)
	}
}

func TestSinglePRLastModuleDriftCannotPublishEvenOneRef(t *testing.T) {
	ctx := context.Background()
	workspace, remote, req := singlePRWorkspace(t)
	before, err := gitCommand(ctx, remote, "show-ref")
	require.NoError(t, err)
	plan, err := PlanPublish(ctx, workspace, &req)
	require.NoError(t, err)
	renderCellTreeImage(t, workspace, "billing", "ledger", "acme-billing", "staging", "sha256:"+strings.Repeat("d", 64))
	renderedCell(t, ctx, workspace, selectedEnvironment(t, workspace, "staging"))
	_, err = Publish(ctx, workspace, &PublishMutation{Request: req, PlanID: plan.ID, Carriers: plan.Carriers}, preparedPermit)
	require.ErrorContains(t, err, "stale")
	after, err := gitCommand(ctx, remote, "show-ref")
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestSinglePRRefusesUnsafeReviewTargets(t *testing.T) {
	ctx := context.Background()
	workspace, remote, req := singlePRWorkspace(t)
	before, err := gitCommand(ctx, remote, "show-ref")
	require.NoError(t, err)
	for branch, want := range map[string]string{
		"":     "explicit review branch",
		"main": "must differ",
		serviceSnapshotBranch("shop", req.Environment):    "collision",
		serviceSnapshotBranch("billing", req.Environment): "collision",
	} {
		req.PromotionBranch = branch
		_, err = PlanPublish(ctx, workspace, &req)
		require.ErrorContains(t, err, want)
	}
	req.PromotionBranch = "review/test"
	req.Module = "shop"
	_, err = PlanPublish(ctx, workspace, &req)
	require.ErrorContains(t, err, "delivery host")
	after, err := gitCommand(ctx, remote, "show-ref")
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestSinglePRServerRefusalCannotPublishReviewBranch(t *testing.T) {
	ctx := context.Background()
	workspace, remote, req := singlePRWorkspace(t)
	before, err := gitCommand(ctx, remote, "show-ref")
	require.NoError(t, err)
	plan, err := PlanPublish(ctx, workspace, &req)
	require.NoError(t, err)
	// Only the final snapshot is unwritable. The review branch must stay absent.
	gitRun(t, remote, "config", "receive.hideRefs", "refs/heads/"+serviceSnapshotBranch("billing", req.Environment))
	_, err = Publish(ctx, workspace, &PublishMutation{Request: req, PlanID: plan.ID, Carriers: plan.Carriers}, preparedPermit)
	require.ErrorContains(t, err, "publish composition snapshots before review")
	after, err := gitCommand(ctx, remote, "show-ref")
	require.NoError(t, err)
	// Some Git servers reject the entire push. Others filter the hidden
	// ref before applying the transaction. Only the planned shop snapshot
	// may have been added, and only at its exact reviewed revision.
	require.Len(t, plan.Members, 2)
	shop := plan.Members[0]
	require.Equal(t, "shop", shop.Module)
	if after != before {
		snapshot := shop.SnapshotRevision + " refs/heads/" + serviceSnapshotBranch(shop.Module, req.Environment)
		require.ElementsMatch(t, append(strings.Split(before, "\n"), snapshot), strings.Split(after, "\n"))
		t.Log("server retained only the planned shop snapshot alongside main")
	}

	// After the server permits both refs, a new plan must recover without
	// deleting snapshots, force-pushing or merging the review.
	gitRun(t, remote, "config", "--unset", "receive.hideRefs")
	retry, err := PlanPublish(ctx, workspace, &req)
	require.NoError(t, err)
	require.Equal(t, plan.BaseRevision, retry.BaseRevision)
	require.Len(t, retry.Members, 2)
	requireCompleteReview(t, workspace, remote, req, retry)
	if after != before {
		gitRun(t, remote, "merge-base", "--is-ancestor", shop.SnapshotRevision, serviceSnapshotBranch(shop.Module, req.Environment))
	}
}
