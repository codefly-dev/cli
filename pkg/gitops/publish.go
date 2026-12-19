package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	solutionhost "github.com/codefly-dev/authority/libraries/solutionhost/go"
	"github.com/codefly-dev/cli/pkg/delivery/signing"
	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/gh"
	"github.com/codefly-dev/cli/pkg/internal/mutationauthority"
	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/core/resources"
	"github.com/google/go-github/v89/github"
)

var (
	scpGitURLPattern     = regexp.MustCompile(`^git@github\.com:([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?$`)
	githubSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	pathComponentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

const (
	httpsScheme   = "https"
	sshScheme     = "ssh"
	jsonExtension = ".json"
	yamlExtension = ".yaml"
	ymlExtension  = ".yml"
)

type preparedRepository struct {
	dir     string
	cleanup func()
	plan    PublishPlan
}

type repositoryConfig struct {
	RepoURL      string
	FetchRepoURL string
	Path         string
	Branch       string
}

func PlanPublish(ctx context.Context, workspace *resources.Workspace, request *PublishRequest) (PublishPlan, error) {
	prepared, err := preparePublish(ctx, workspace, request, "", false)
	if err != nil {
		return PublishPlan{}, err
	}
	defer prepared.cleanup()
	return prepared.plan, nil
}

func Publish(ctx context.Context, workspace *resources.Workspace, mutation *PublishMutation, permit mutationauthority.PreparedPermit) (PublishResult, error) {
	if err := permit.Validate(); err != nil {
		return PublishResult{}, err
	}
	if mutation.PlanID == "" {
		return PublishResult{}, fmt.Errorf("publish requires an inspected plan ID")
	}
	mutation.Request.Carriers = mutation.Carriers
	inspected, err := preparePublish(ctx, workspace, &mutation.Request, "", false)
	if err != nil {
		return PublishResult{}, err
	}
	if inspected.plan.ID != mutation.PlanID {
		current := inspected.plan.ID
		inspected.cleanup()
		return PublishResult{}, fmt.Errorf("publish plan is stale: prepared %s, current %s", mutation.PlanID, current)
	}
	if mutation.Request.SinglePR {
		defer inspected.cleanup()
		if !inspected.plan.Delivers() {
			return PublishResult{}, ErrNoChanges
		}
		return commitAndPublish(ctx, workspace, inspected, &mutation.Request)
	}
	inspected.cleanup()
	prepared, err := preparePublish(ctx, workspace, &mutation.Request, "", true, inspected.plan.LocalRepository)
	if err != nil {
		return PublishResult{}, err
	}
	defer prepared.cleanup()
	if prepared.plan.ID != mutation.PlanID {
		return PublishResult{}, fmt.Errorf("publish plan changed while advertising its snapshot: prepared %s, current %s", mutation.PlanID, prepared.plan.ID)
	}
	if violation := firstContractViolation(prepared.plan.ContractChecks); violation != "" {
		return PublishResult{}, fmt.Errorf("gitops publish blocked by contract admission: %s", violation)
	}
	return commitAndPublish(ctx, workspace, prepared, &mutation.Request)
}

func PlanRollback(ctx context.Context, workspace *resources.Workspace, request *RollbackRequest) (RollbackPlan, error) {
	prepared, revision, err := prepareRollback(ctx, workspace, request, false)
	if err != nil {
		return RollbackPlan{}, err
	}
	defer prepared.cleanup()
	return RollbackPlan{PublishPlan: prepared.plan, ToRevision: revision}, nil
}

func Rollback(ctx context.Context, workspace *resources.Workspace, mutation *RollbackMutation, permit mutationauthority.PreparedPermit) (PublishResult, error) {
	if err := permit.Validate(); err != nil {
		return PublishResult{}, err
	}
	if mutation.PlanID == "" {
		return PublishResult{}, fmt.Errorf("rollback requires an inspected plan ID")
	}
	mutation.Request.Carriers = mutation.Carriers
	inspected, _, err := prepareRollback(ctx, workspace, &mutation.Request, false)
	if err != nil {
		return PublishResult{}, err
	}
	if inspected.plan.ID != mutation.PlanID {
		current := inspected.plan.ID
		inspected.cleanup()
		return PublishResult{}, fmt.Errorf("rollback plan is stale: prepared %s, current %s", mutation.PlanID, current)
	}
	inspected.cleanup()
	// The rollback's snapshot — the restored workloads with their re-settled
	// documents — is advertised as a publish's is, so the Applications can
	// reach the revision they are stamped with.
	prepared, _, err := prepareRollback(ctx, workspace, &mutation.Request, true, inspected.plan.LocalRepository)
	if err != nil {
		return PublishResult{}, err
	}
	defer prepared.cleanup()
	if prepared.plan.ID != mutation.PlanID {
		return PublishResult{}, fmt.Errorf("rollback plan changed while advertising its snapshot: prepared %s, current %s", mutation.PlanID, prepared.plan.ID)
	}
	if violation := firstContractViolation(prepared.plan.ContractChecks); violation != "" {
		return PublishResult{}, fmt.Errorf("gitops rollback blocked by contract admission: %s", violation)
	}
	request := mutation.Request.PublishRequest
	if request.CommitMessage == "" {
		request.CommitMessage = "Re-promote " + mutation.Request.Module + " from " + mutation.Request.ToRevision
	}
	return commitAndPublish(ctx, workspace, prepared, &request)
}

func preparePublish(
	ctx context.Context,
	workspace *resources.Workspace,
	request *PublishRequest,
	restoreRevision string,
	publishSnapshot bool,
	expected ...*LocalRepositoryIdentity,
) (*preparedRepository, error) {
	if err := validatePublishRequest(workspace, request); err != nil {
		return nil, err
	}
	if request.SinglePR {
		return prepareSinglePR(ctx, workspace, request, restoreRevision)
	}
	return prepareModulePublish(ctx, workspace, request, restoreRevision, publishSnapshot, expected)
}

func prepareModulePublish(
	ctx context.Context,
	workspace *resources.Workspace,
	request *PublishRequest,
	restoreRevision string,
	publishSnapshot bool,
	expected []*LocalRepositoryIdentity,
) (*preparedRepository, error) {
	if err := rejectUnboundPublication(ctx, workspace, request.Module); err != nil {
		return nil, err
	}
	config, repositorySlug, baseBranch, pathRoot, err := resolveGitops(workspace, request.Environment, request.Local)
	if err != nil {
		return nil, err
	}
	localFetchHost, err := localFetchRemoteHost(workspace, request, config)
	if err != nil {
		return nil, err
	}
	if err = refuseSharedDeliveryPath(workspace, request.Environment, request.Local); err != nil {
		return nil, err
	}
	publication, err := newDeliveryPublication(request, baseBranch)
	if err != nil {
		return nil, err
	}
	// The environment's host block shapes delivery on every publish, a rollback
	// included: what a rollback re-delivers is settled against the base branch
	// and signed now, exactly as a render is, never restored as the bytes an
	// earlier publish signed.
	env, err := orchestration.SelectEnvironment(workspace, request.Environment)
	if err != nil {
		return nil, err
	}
	if err = publication.addressHost(ctx, workspace, env); err != nil {
		return nil, err
	}
	rendered := moduleRenderDestination(workspace, request.Environment, request.Module)
	var inventory Inventory
	if restoreRevision == "" && !request.RefreshTelemetry {
		if inventory, err = loadRenderedPublication(ctx, workspace, request, env, rendered, pathRoot); err != nil {
			return nil, err
		}
	}

	promotionBranch := promotionBranchFor(request)
	selfPromotes := publication.selfPromotes(env)
	source, bound, err := publication.bindRepository(ctx, config.RepoURL, selfPromotes, expected)
	if err != nil {
		return nil, err
	}
	repo, cleanup, baseRevision, branchRevision, replacesRevision, err := clonePromotionRepository(ctx, source, baseBranch, promotionBranch, selfPromotes, bound)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*preparedRepository, error) {
		cleanup()
		return nil, err
	}
	targetPath := deliveryModulePath(pathRoot, request.Module)
	target, err := confinedJoin(repo, targetPath)
	if err != nil {
		return fail(err)
	}
	if request.RefreshTelemetry {
		if err = admitTelemetryRefresh(request, restoreRevision, promotionBranch, baseRevision, branchRevision, replacesRevision); err != nil {
			return fail(err)
		}
		restoreRevision = baseRevision
	}
	cell, owned, publishedPaths, carriedCell, err := publicationCellPaths(workspace, env, pathRoot, targetPath, restoreRevision)
	if err != nil {
		return fail(err)
	}
	base := &compositionBase{
		repo: repo, gitopsPath: pathRoot, branch: baseBranch, revision: baseRevision,
		module: request.Module, restoreRevision: restoreRevision, hostsDelivery: inventory.HostsDelivery,
	}
	baseCell, claim, removals, err := judgeCompositionRemovals(ctx, workspace, env, cell, base)
	if err != nil {
		return fail(err)
	}
	if request.RefreshTelemetry && removals.any() {
		return fail(errors.New("telemetry refresh would withdraw another delivery"))
	}
	publishedPaths = append(publishedPaths, removals.removed...)
	publication.options.Withdraw = removals.withdraw
	if err = refuseUnrelatedPromotionChanges(ctx, repo, baseRevision, promotionBranch, owned, claim.owns(pathRoot), branchRevision, replacesRevision); err != nil {
		return fail(err)
	}
	clone := &publicationClone{
		repo: repo, target: target, targetPath: targetPath, config: config,
		publishSnapshot: publishSnapshot, localFetchHost: localFetchHost, publication: publication,
	}
	snapshotRevision, inventory, err := stagePublicationTree(ctx, workspace, request, env, clone, rendered, &inventory, restoreRevision)
	if err != nil {
		return fail(err)
	}
	contractChecks := checkContracts(&inventory, resolveGitopsModuleInventory(ctx, repo, baseBranch, pathRoot), request.AllowUnresolvedContracts)
	staleConsumers, err := holdBaseConsumers(ctx, workspace, env, request, repo, baseBranch, pathRoot, restoreRevision, &inventory)
	if err != nil {
		return fail(err)
	}
	allowedRemovals, undeclaredRemovals, err := scopeAndHoldCell(cell, carriedCell != "", env, baseBranch, baseCell, request, claim)
	if err != nil {
		return fail(err)
	}
	// What the module's tree runs is held to what the cell will approve once
	// this merges: a promotion the cell's admission would refuse is refused
	// here, before a pull request exists.
	if err = holdTreeToCell(ctx, env, rendered, &inventory, cell, base); err != nil {
		return fail(err)
	}
	// The cell file is carried only once it has been held to the base branch's,
	// so a file whose removals nobody named is never staged, and only then is
	// everything this publication writes staged together.
	if err = carryCell(cell, carriedCell, repo); err != nil {
		return fail(err)
	}
	changed, diff, err := stagePublication(ctx, repo, firstNonEmpty(branchRevision, baseRevision), branchRevision, publishedPaths)
	if err != nil {
		return fail(err)
	}
	plan := PublishPlan{
		Repository: config.RepoURL, RepositorySlug: repositorySlug,
		Path: targetPath, BaseBranch: baseBranch, BaseRevision: baseRevision,
		PromotionBranch: promotionBranch, BranchRevision: branchRevision,
		ExistingCommit: branchRevision, ReplacesBranchRevision: replacesRevision,
		Module: request.Module, Environment: request.Environment,
		RenderDigest: inventory.Digest, SnapshotRevision: snapshotRevision,
		Changed: changed, Diff: diff, ContractChecks: contractChecks,
		Delivery:               inventory.Delivery,
		StaleConsumers:         staleConsumers,
		CellRemovals:           allowedRemovals,
		UndeclaredCellRemovals: undeclaredRemovals,
		RemovedModules:         removals.removed,
		HostWithdrawals:        withdrawnByHost(inventory.Delivery, removals.withdraw),
		CellFile:               carriedCell,
		CellNotice:             cellNotice(env, cell, restoreRevision, request.Module, request.RefreshTelemetry),
		Carriers:               publication.options.Carriers,
		SelfPromotes:           selfPromotes,
		LocalRepository:        bound,
	}
	if err = verifyBoundRepository(ctx, bound, config.RepoURL); err != nil {
		return fail(err)
	}
	plan.ID, err = publishPlanID(&plan, restoreRevision)
	if err != nil {
		return fail(err)
	}
	return &preparedRepository{
		dir: repo, cleanup: cleanup, plan: plan,
	}, nil
}

// renderedHopFeed is what a render's publish of module feeds the hop's route
// table (hopRouteFeed). A rollback re-delivers a tree whose published catalog
// is not the one the composition's sources feed the hop now, so it feeds
// nothing the hop is held to.
func renderedHopFeed(ctx context.Context, workspace *resources.Workspace, env *environments.Environment, module, baseBranch, restoreRevision string) (map[string]string, error) {
	if restoreRevision != "" {
		return nil, nil
	}
	fed, err := hopRouteFeed(ctx, workspace, env, module)
	if err != nil {
		return nil, fmt.Errorf("the hop route table %s is published into cannot be read, so whether the hop delivered on %s routes it is unknown: %w", module, baseBranch, err)
	}
	return fed, nil
}

// holdBaseConsumers refuses the publication while a module on the delivery
// base reads a workspace configuration group at a digest this render moved
// (refuseStaleBaseConsumers), and otherwise describes, for the plan, the
// base's consumers that are stale against it. The groups the module feeds
// without consuming them — the hop's route table, for a module published
// through the composition's hop (renderedHopFeed) — hold the base's consumers
// of those the same way.
func holdBaseConsumers(ctx context.Context, workspace *resources.Workspace, env *environments.Environment, request *PublishRequest, repo, baseBranch, pathRoot, restoreRevision string, inventory *Inventory) ([]string, error) {
	fed, err := renderedHopFeed(ctx, workspace, env, request.Module, baseBranch, restoreRevision)
	if err != nil {
		return nil, err
	}
	digests := maps.Clone(inventory.WorkspaceConfigurationDigests)
	if digests == nil {
		digests = map[string]string{}
	}
	maps.Copy(digests, fed)
	staleOnBase, err := staleBaseConsumers(ctx, repo, baseBranch, pathRoot, request.Module, digests)
	if err != nil {
		return nil, err
	}
	if err = refuseStaleBaseConsumers(workspace.Dir(), request.Environment, baseBranch, staleOnBase); err != nil {
		return nil, err
	}
	return describeStaleConsumers(staleOnBase), nil
}

// newDeliveryPublication selects the custody and reuse rules for this publish.
func newDeliveryPublication(request *PublishRequest, baseBranch string) (*deliveryPublication, error) {
	publication := &deliveryPublication{baseBranch: baseBranch, options: deliveryPublishOptions{
		Signer: request.Signer, AllowUnsigned: request.Local, Module: request.Module,
	}, local: request.Local, supplied: request.Signer != nil}
	if request.Local && request.Signer == nil {
		publication.options.Signer = &signing.Unavailable{Reason: "a local qualification publish delivers its documents unsigned"}
	}
	// The carriers an inspected plan signed: the publish executing it
	// delivers those exact bytes, so the plan it compares against is the one
	// it was given — signing is once, in the plan, and reuse is verified.
	publication.options.Reuse = request.Carriers
	publication.options.Executing = request.Carriers != nil
	publication.options.Resign = request.Resign
	publication.options.Advance = request.Advance
	return publication, nil
}

// requireReleaseIdentity refuses hosted publication without both key checks.
func (p *deliveryPublication) requireReleaseIdentity() error {
	if p.options.AllowUnsigned || p.options.Signer != nil && p.options.SelfCheck != nil && p.options.ReuseCheck != nil {
		return nil
	}
	return signing.ErrNoIdentity
}

// holdToReleasePolicy admits the custody key before any document is signed.
func (p *deliveryPublication) holdToReleasePolicy(env *environments.Environment) error {
	if p.local {
		return nil
	}
	if env.Host.Release == nil {
		return fmt.Errorf("environment %s declares a host but no host.release.key_id", env.Name)
	}
	signer := p.options.Signer
	if signer == nil {
		signer = signing.FromEnvironment(nil)
	}
	if unavailable, ok := signer.(*signing.Unavailable); ok {
		_, err := unavailable.Sign(nil)
		return err
	}
	check, err := signing.KeyCheck(signer, solutionhost.KeyKindRelease, env.Host.Domain, env.Host.Release.KeyID)
	if err != nil {
		return err
	}
	p.options.Signer, p.options.SelfCheck, p.options.ReuseCheck = signer, check, check
	return nil
}

// Tests replace custody only; verification remains core's real verifier.
var developerSigner = signing.LoadOrCreateDeveloperKey

// signAsDeveloper uses the one machine key only when the local host lists it.
func (p *deliveryPublication) signAsDeveloper(env *environments.Environment) error {
	if !p.local {
		return nil
	}
	if len(env.Host.Developers) == 0 {
		p.options.Signer = &signing.Unavailable{Reason: "a local qualification host lists no developer key"}
		p.options.AllowUnsigned = true
		return nil
	}
	if !env.DeclaresLocalK3d() {
		return fmt.Errorf("environment %s lists host.developers but declares no local k3d cluster (cluster.kind: k3d, cluster.context: k3d-<name>); a developer signs only for a declared local cluster", env.Name)
	}
	p.options.AllowUnsigned = false
	signer := p.options.Signer
	if !p.supplied {
		var err error
		signer, err = developerSigner()
		if err != nil {
			return err
		}
	}
	admitted := false
	for _, developer := range env.Host.Developers {
		if developer.KeyID == signer.KeyID() {
			admitted = true
		}
	}
	if !admitted {
		return fmt.Errorf("your developer key is %s; add `- key_id: %s` under host.developers of environment %s", signer.KeyID(), signer.KeyID(), env.Name)
	}
	check, err := signing.KeyCheck(signer, solutionhost.KeyKindPerson, env.Host.Domain, signer.KeyID())
	if err != nil {
		return err
	}
	p.options.Signs = "a local publish to " + env.Name + " requires its admitted developer key"
	p.options.Signer, p.options.SelfCheck, p.options.ReuseCheck = signer, check, check
	return nil
}

// selfPromotes reports whether this publish is a LOCAL PROMOTION: a --local
// publish to a k3d environment whose host lists developers. There is no
// reviewer on a developer's own cluster — the developer is author and
// approver, and the key signature the publish makes and checks against
// host.developers is the approval — so the publish advances the base branch
// of the local delivery repository itself. Generations are settled against
// that branch, so without the promotion every rebuild would settle at the
// generation of the last one with other content, which a host refuses as a
// rewrite. A non-local publish, or a local one to a host listing no
// developer, keeps the review: its base branch moves only by a merge.
func (p *deliveryPublication) selfPromotes(env *environments.Environment) bool {
	return p.local && env.DeclaresLocalK3d() && env.Host != nil && len(env.Host.Developers) > 0
}

// addressHost points the publication at the environment's host: the delivery
// API its Jobs post to, and the host and the domain its
// documents must declare.
func (p *deliveryPublication) addressHost(ctx context.Context, workspace *resources.Workspace, env *environments.Environment) error {
	p.workspace, p.env = workspace, env
	// Hosted delivery is what needs the release identity; a publication with
	// no host delivers nothing signed and needs none. (An environment that
	// dropped its host while documents are rendered for it is refused later,
	// by refuseUnaddressedDocuments, not admitted here.)
	if env.Host != nil {
		if err := p.signAsDeveloper(env); err != nil {
			return err
		}
		if err := p.holdToReleasePolicy(env); err != nil {
			return err
		}
		if err := p.requireReleaseIdentity(); err != nil {
			return err
		}
	}
	target, err := resolveDeliveryTarget(ctx, workspace, env)
	if err != nil {
		return err
	}
	p.options.Target = target
	// A host that declares codefly.dev/composition takes BOTH signed halves,
	// so the publish that settles the Core half must also be able to read each
	// module's declaration. Read the same five things a native run reads, from
	// the same composed workspace, so neither producer of the authority half
	// can read a different module than the other.
	if target != nil && target.Composition {
		sources := WorkspaceAuthoritySources(workspace, env)
		p.options.Declarations = &sources
	}
	if env.Host != nil {
		p.options.Domain = env.Host.Domain
		p.options.Coordinate = env.Host.Coordinate
		p.options.TrustDomain = env.Host.TrustDomain
	}
	return nil
}

// loadRenderedPublication reads the tree the render left in the workspace and
// holds the groups it bakes in to the composition as it is now, and to the
// sibling consumers rendered beside it: each refusal is lifted by one render,
// named.
func loadRenderedPublication(
	ctx context.Context,
	workspace *resources.Workspace,
	request *PublishRequest,
	env *environments.Environment,
	rendered, pathRoot string,
) (Inventory, error) {
	inventory, err := loadPublicationInventory(ctx, workspace, request, rendered, pathRoot)
	if err != nil {
		return Inventory{}, err
	}
	if err = validatePublicationPermissions(ctx, workspace, request.Module, env, inventory.Units); err != nil {
		return Inventory{}, err
	}
	if err = holdRenderedGroups(ctx, workspace, request, env, &inventory); err != nil {
		return Inventory{}, err
	}
	return inventory, nil
}

// validatePublicationPermissions checks the permissions of the module a
// publication carries, when the workspace holds it; a module it does not hold
// is a solution's render, whose units must all be that solution's. Each
// refusal names its own reason.
func validatePublicationPermissions(ctx context.Context, workspace *resources.Workspace, moduleName string, env *environments.Environment, units []InventoryUnit) error {
	module, err := workspace.LoadModuleFromName(ctx, moduleName)
	switch {
	case err == nil:
		return ValidateModulePermissions(ctx, workspace, module, env)
	case !isModuleNotFound(err):
		return err
	}
	return validateSolutionUnits(moduleName, units)
}

// isModuleNotFound tells a workspace that holds no module of the name from a
// module that exists and cannot be loaded; core reports the first by message.
func isModuleNotFound(err error) bool {
	return strings.Contains(err.Error(), "cannot find module")
}

// holdRenderedGroups holds a tree about to be published — a render's or a
// rollback's — to the workspace configuration groups as they are now. The
// groups held against are the ones the composition's services and contract
// consume NOW, derived from the composition at publish, not re-read from the
// digests the render recorded, which could not say that a group consumed
// since the render exists at all.
func holdRenderedGroups(ctx context.Context, workspace *resources.Workspace, request *PublishRequest, env *environments.Environment, inventory *Inventory) error {
	var current map[string]string
	var err error
	module, loadErr := workspace.LoadModuleFromName(ctx, request.Module)
	switch {
	case loadErr == nil:
		current, err = currentGroupDigests(ctx, workspace, env, module)
	case isModuleNotFound(loadErr):
		// No sources for this module in the workspace — a packaged solution
		// — so the groups held against are the ones its render recorded,
		// digested as the environment provides them now; a group consumed
		// since that render is not findable here, and the doc says so.
		current, err = digestRecordedGroups(ctx, workspace, env, inventory.WorkspaceConfigurationDigests)
	default:
		return fmt.Errorf("the module %s this publish delivers cannot be loaded from the workspace, so the configuration groups its services consume now are unknown: %w", request.Module, loadErr)
	}
	if err != nil {
		return err
	}
	if err = refuseStaleRender(request.Module, request.Environment, inventory.WorkspaceConfigurationDigests, current); err != nil {
		return err
	}
	if err = refuseStaleDeclaration(env, inventory); err != nil {
		return err
	}
	return refuseStaleGroupConsumers(workspace.Dir(), request.Module, request.Environment, inventory.WorkspaceConfigurationDigests)
}

// refuseSharedDeliveryPath refuses to publish an environment whose delivery
// path — repository, branch and path — another environment of the workspace
// delivers to as well, when either declares a host: a module tree there is
// replaced whole by whichever environment publishes last, so the other's
// delivered generations and tombstones would become absence, and a replay
// would have no record of what was withdrawn. Each hosted environment needs a
// path of its own.
func refuseSharedDeliveryPath(workspace *resources.Workspace, environment string, local bool) error {
	self, err := environments.Select(workspace, environment)
	if err != nil {
		return err
	}
	config, _, branch, root, err := resolveGitops(workspace, environment, local)
	if err != nil {
		return err
	}
	for _, resource := range workspace.Environments {
		if resource == nil || resource.Name == environment {
			continue
		}
		other, selectErr := environments.Select(workspace, resource.Name)
		if selectErr != nil {
			return selectErr
		}
		if self.Host == nil && other.Host == nil {
			continue
		}
		otherConfig, _, otherBranch, otherRoot, resolveErr := resolveGitops(workspace, resource.Name, local)
		if resolveErr != nil {
			// An environment that delivers nowhere shares nothing.
			continue
		}
		if otherConfig.RepoURL == config.RepoURL && otherBranch == branch && otherRoot == root {
			return fmt.Errorf("environments %s and %s both deliver to %s on branch %s at %s; an environment that declares a host needs a delivery path of its own, or one publish would erase the other's delivered generations and tombstones", environment, resource.Name, config.RepoURL, branch, root)
		}
	}
	return nil
}

// refuseUnrelatedPromotionChanges holds an existing promotion branch — the
// tip a publish continues, or the stale tip it replaces — to the module's own
// path and its cell: anything else on it is someone else's work, which this
// publish must neither carry nor overwrite. An empty revision is no branch.
func refuseUnrelatedPromotionChanges(ctx context.Context, repo, baseRevision, promotionBranch string, published []string, alsoOwns func(string) bool, branchRevisions ...string) error {
	owned := func(changed string) bool {
		for _, path := range published {
			if changed == path || strings.HasPrefix(changed, path+"/") {
				return true
			}
		}
		return alsoOwns != nil && alsoOwns(changed)
	}
	for _, branchRevision := range branchRevisions {
		if branchRevision == "" {
			continue
		}
		existing, err := changedPathsBetween(ctx, repo, baseRevision, branchRevision)
		if err != nil {
			return err
		}
		for _, changed := range existing {
			if !owned(changed) {
				return fmt.Errorf("promotion branch %s contains unrelated change %s", promotionBranch, changed)
			}
		}
	}
	return nil
}

// publicationClone is the promotion clone a publication is staged into, with
// what snapshotting a tree there needs.
type publicationClone struct {
	repo, target, targetPath string
	config                   *repositoryConfig
	publishSnapshot          bool
	localFetchHost           string
	publication              *deliveryPublication
}

// stageRenderedPublication publishes the tree the render left in the
// workspace: snapshotted, settled and signed, with its cell contribution
// staged beside it.
// promotionBranchFor is the branch a publication is proposed on: the one the
// request names, or the module's own for this environment and operation.
func promotionBranchFor(request *PublishRequest) string {
	if request.PromotionBranch != "" {
		return request.PromotionBranch
	}
	prefix := "codefly/promote-"
	if request.RefreshTelemetry {
		prefix = "codefly/refresh-telemetry-"
	}
	return prefix + sanitizeRef(request.Module) + "-" + sanitizeRef(request.Environment)
}

// admitTelemetryRefresh holds a telemetry refresh to its own branch and to
// being the only operation of its publication.
func admitTelemetryRefresh(request *PublishRequest, restoreRevision, promotionBranch, baseRevision, branchRevision, replacesRevision string) error {
	if err := holdTelemetryPromotionBranch(baseRevision, branchRevision, replacesRevision); err != nil {
		return fmt.Errorf("promotion branch %s: %w", promotionBranch, err)
	}
	if restoreRevision != "" || len(request.AllowCellRemovals) != 0 || len(request.Advance) != 0 || request.Resign {
		return errors.New("telemetry refresh cannot be combined with another publication operation")
	}
	return nil
}

// stagePublicationTree stages the module's tree in the clone: the render of
// this checkout, or the tree of the revision a rollback restores.
func stagePublicationTree(
	ctx context.Context,
	workspace *resources.Workspace,
	request *PublishRequest,
	env *environments.Environment,
	clone *publicationClone,
	rendered string,
	inventory *Inventory,
	restoreRevision string,
) (string, Inventory, error) {
	if restoreRevision == "" {
		return stageRenderedPublication(ctx, workspace, request, clone, rendered, inventory)
	}
	return stageRollbackPublication(ctx, workspace, request, env, clone, restoreRevision)
}

// carryCell stages the cell file with the publication when it carries one.
func carryCell(cell *publicationCell, carriedCell, repo string) error {
	if carriedCell == "" {
		return nil
	}
	return cell.carryInto(repo)
}

// verifyBoundRepository holds a local publication to the repository it was
// bound to; a publication bound to none has nothing to verify.
func verifyBoundRepository(ctx context.Context, bound *LocalRepositoryIdentity, declared string) error {
	if bound == nil {
		return nil
	}
	return bound.verify(ctx, declared)
}

// firstNonEmpty is the first of its values that is set.
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func stageRenderedPublication(
	ctx context.Context,
	workspace *resources.Workspace,
	request *PublishRequest,
	clone *publicationClone,
	rendered string,
	inventory *Inventory,
) (string, Inventory, error) {
	generateBootstrap, err := publicationGeneratesBootstrap(ctx, workspace, request.Module, inventory)
	if err != nil {
		return "", Inventory{}, err
	}
	// Settlement writes into the inventory it is given (the delivery paths it
	// sets); the render's inventory, as the render left it, is what the
	// workspace's cell file is held to.
	snapshotRevision, published, err := prepareServicePublication(
		ctx, clone.repo, clone.target, clone.targetPath, rendered, inventory, generateBootstrap,
		request.Environment, clone.config, clone.publishSnapshot, clone.localFetchHost, clone.publication,
	)
	if err != nil {
		return "", Inventory{}, err
	}
	return snapshotRevision, published, nil
}

// stageRollbackPublication publishes the tree an earlier revision delivered:
// restored into the clone, then snapshotted, settled and signed exactly as a
// render would be. Restoring the old bootstrap and the old carriers verbatim
// would point every Application at a snapshot holding the carriers that
// revision signed, which a host past them refuses.
func stageRollbackPublication(
	ctx context.Context,
	workspace *resources.Workspace,
	request *PublishRequest,
	env *environments.Environment,
	clone *publicationClone,
	restoreRevision string,
) (string, Inventory, error) {
	if err := restoreCloneTree(ctx, clone.repo, clone.targetPath, restoreRevision); err != nil {
		return "", Inventory{}, err
	}
	restored, err := os.MkdirTemp("", "codefly-rollback-")
	if err != nil {
		return "", Inventory{}, err
	}
	defer os.RemoveAll(restored)
	if err = copyTree(clone.target, restored); err != nil {
		return "", Inventory{}, fmt.Errorf("copy the restored tree: %w", err)
	}
	// The restore put the historical revision in place whole, every
	// environment's delivery overlay included; what the base branch delivered
	// comes back before anything is settled, so another environment's
	// tombstone is never replaced by that revision's live bytes. This
	// environment's own historical overlay is in the copy above, and is
	// staged and settled from it as a render's would be.
	if err = restoreDeliveredOverlays(ctx, clone.repo, clone.publication.baseBranch, clone.targetPath); err != nil {
		return "", Inventory{}, err
	}
	if err = ValidateRenderedTree(restored, "", true); err != nil {
		return "", Inventory{}, fmt.Errorf("validate rollback render: %w", err)
	}
	inventory, err := LoadInventory(restored)
	if err != nil {
		return "", Inventory{}, err
	}
	if request.RefreshTelemetry {
		if inventory.Module != request.Module || inventory.OwnedPath != clone.targetPath {
			return "", Inventory{}, fmt.Errorf("delivered inventory for %s at %s does not match module %s at %s", inventory.Module, inventory.OwnedPath, request.Module, clone.targetPath)
		}
		if err = validatePublicationPermissions(ctx, workspace, request.Module, env, inventory.Units); err != nil {
			return "", Inventory{}, err
		}
		if err = refreshDeliveredTelemetry(ctx, restored, env, &inventory); err != nil {
			return "", Inventory{}, err
		}
	}
	// A restored tree is held to the groups as they are now exactly as a
	// render is: a rollback that would resurrect configuration the
	// composition no longer provides is refused, by name, until re-rendered.
	if err = holdRenderedGroups(ctx, workspace, request, env, &inventory); err != nil {
		return "", Inventory{}, err
	}
	generateBootstrap, err := publicationGeneratesBootstrap(ctx, workspace, request.Module, &inventory)
	if err != nil {
		return "", Inventory{}, err
	}
	snapshotRevision, published, err := prepareServicePublication(
		ctx, clone.repo, clone.target, clone.targetPath, restored, &inventory, generateBootstrap,
		request.Environment, clone.config, clone.publishSnapshot, clone.localFetchHost, clone.publication,
	)
	if err != nil {
		return "", Inventory{}, err
	}
	return snapshotRevision, published, nil
}

// resolveGitopsModuleInventory resolves a consumed contract's exposing module
// against its rendered inventory at
// <gitopsPath>/modules/<module>/.codefly-render.json (deliveryModulePath),
// read from
// the base branch (refs/remotes/origin/baseBranch) rather than repo's checked-
// out working tree. The working tree is the promotion branch, which is
// long-lived and reused across every publish for the module owning it
// (clonePromotionRepository checks it out as-is when it already exists and
// contains the base); only
// the one module path actively being republished ever gets refreshed from
// history, so any *other* module's working-tree copy can be arbitrarily stale
// relative to main. Reading the git blob directly from the base branch is the
// only way to see the exposing module's true, currently-reviewed state.
//
// module is untrusted — it comes from contract provenance that ultimately
// traces back to a library a service depends on — so it is validated as a
// safe path component before being used to build the blob's tree path; unlike
// a filesystem path, a git tree pathspec has no ".." escape to confine, but
// the same validation keeps the error message meaningful and rejects
// injection of ":" or "/" that could otherwise be mistaken for ref syntax.
func resolveGitopsModuleInventory(ctx context.Context, repo, baseBranch, gitopsPath string) func(module string) (*Inventory, error) {
	return func(module string) (*Inventory, error) {
		if err := validatePathComponent("consumed contract module", module); err != nil {
			return nil, err
		}
		relative := filepath.ToSlash(filepath.Join(deliveryModulePath(gitopsPath, module), InventoryFilename))
		blob := "refs/remotes/origin/" + baseBranch + ":" + relative
		if _, err := gitCommand(ctx, repo, "cat-file", "-e", blob); err != nil {
			return nil, fmt.Errorf("module %s has no inventory on %s: %w", module, baseBranch, os.ErrNotExist)
		}
		data, err := gitCommandBytes(ctx, repo, "show", blob)
		if err != nil {
			return nil, err
		}
		inventory, err := decodeInventory(data, "render")
		if err != nil {
			return nil, err
		}
		return &inventory, nil
	}
}

// checkContracts admits every consumed contract carried by the consumer
// inventory's units against the exposing module's inventory, resolved through
// resolve. It is pure and side-effect free: resolve is the only way it reaches
// outside the consumer inventory, which is what lets tests exercise it against
// hand-built inventories without a real GitOps checkout. allowUnresolved
// downgrades a consumed contract to skipped only when the exposing module
// genuinely has no inventory yet (resolve's error satisfies
// errors.Is(err, os.ErrNotExist)) — every other resolve failure (an unsafe
// module name, a corrupt or non-canonical host inventory, an unsupported
// schema) stays a hard violation and carries resolve's real error text,
// regardless of the flag.
func checkContracts(consumer *Inventory, resolve func(module string) (*Inventory, error), allowUnresolved bool) []ContractCheck {
	var checks []ContractCheck
	for i := range consumer.Units {
		unit := &consumer.Units[i]
		for j := range unit.Contracts {
			contract := &unit.Contracts[j]
			if contract.Role != ContractRoleConsumes {
				continue
			}
			checks = append(checks, checkContract(unit.Name, contract, resolve, allowUnresolved))
		}
	}
	return checks
}

func checkContract(unitName string, contract *InventoryContract, resolve func(string) (*Inventory, error), allowUnresolved bool) ContractCheck {
	check := ContractCheck{Unit: unitName, Module: contract.Module, Service: contract.Service, Endpoint: contract.Endpoint}
	host, err := resolve(contract.Module)
	if err == nil && host == nil {
		err = fmt.Errorf("resolver returned no inventory for module %s", contract.Module)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if allowUnresolved {
				check.Status = ContractCheckSkipped
				check.Message = fmt.Sprintf(
					"consumes %s/%s/%s: module %s is not deployed yet in the target GitOps tree (allowed by --allow-unresolved-contracts)",
					contract.Module, contract.Service, contract.Endpoint, contract.Module,
				)
				return check
			}
			check.Status = ContractCheckViolation
			check.Message = fmt.Sprintf(
				"consumes %s/%s/%s but module %s is not deployed in the target GitOps tree",
				contract.Module, contract.Service, contract.Endpoint, contract.Module,
			)
			return check
		}
		check.Status = ContractCheckViolation
		check.Message = fmt.Sprintf(
			"consumes %s/%s/%s but module %s's inventory could not be resolved: %v",
			contract.Module, contract.Service, contract.Endpoint, contract.Module, err,
		)
		return check
	}
	var exposed *InventoryContract
	for idx := range host.Units {
		hostUnit := &host.Units[idx]
		if hostUnit.Name != contract.Service {
			continue
		}
		for i := range hostUnit.Contracts {
			candidate := hostUnit.Contracts[i]
			if candidate.Role == ContractRoleExposes && candidate.Endpoint == contract.Endpoint {
				exposed = &candidate
				break
			}
		}
	}
	if exposed == nil {
		check.Status = ContractCheckViolation
		check.Message = fmt.Sprintf("module %s no longer exposes %s/%s", contract.Module, contract.Service, contract.Endpoint)
		return check
	}
	if exposed.Package != contract.Package {
		check.Status = ContractCheckViolation
		check.Message = fmt.Sprintf(
			"module %s now exposes %s/%s as proto package %s, not the consumed package %s",
			contract.Module, contract.Service, contract.Endpoint, exposed.Package, contract.Package,
		)
		return check
	}
	if host.Package == nil {
		check.Status = ContractCheckViolation
		check.Message = fmt.Sprintf(
			"module %s has no package version recorded and does not satisfy consumed contract %s/%s",
			contract.Module, contract.Service, contract.Endpoint,
		)
		return check
	}
	compatibleNewerHost := false
	if contract.Constraint != "" {
		constraint, err := semver.NewConstraint(contract.Constraint)
		if err != nil {
			check.Status = ContractCheckViolation
			check.Message = fmt.Sprintf("consumed constraint %q is invalid: %v", contract.Constraint, err)
			return check
		}
		hostVersion, err := semver.NewVersion(host.Package.Version)
		if err != nil {
			check.Status = ContractCheckViolation
			check.Message = fmt.Sprintf("module %s package version %q is invalid", contract.Module, host.Package.Version)
			return check
		}
		if !constraint.Check(hostVersion) {
			check.Status = ContractCheckViolation
			check.Message = fmt.Sprintf(
				"module %s package %s does not satisfy consumed constraint %s",
				contract.Module, host.Package.Version, contract.Constraint,
			)
			return check
		}
		pinnedVersion, err := semver.NewVersion(contract.Version)
		if err != nil {
			check.Status = ContractCheckViolation
			check.Message = fmt.Sprintf("consumed pinned version %q is invalid", contract.Version)
			return check
		}
		// Only a host that is semantically newer than the version the client was
		// generated from is "drift" (a compatible upgrade the client hasn't caught
		// up to yet). A host that is the same version or older with a different
		// digest is inconsistent data, not a benign upgrade, and stays a violation.
		compatibleNewerHost = hostVersion.GreaterThan(pinnedVersion)
	} else if host.Package.Version != contract.Version {
		check.Status = ContractCheckViolation
		check.Message = fmt.Sprintf(
			"module %s package %s does not satisfy pinned version %s",
			contract.Module, host.Package.Version, contract.Version,
		)
		return check
	}
	if exposed.Digest != contract.Digest {
		if compatibleNewerHost {
			check.Status = ContractCheckDrift
			check.Message = fmt.Sprintf(
				"module %s package %s satisfies %s but the client was generated from an older contract",
				contract.Module, host.Package.Version, contract.Constraint,
			)
			return check
		}
		check.Status = ContractCheckViolation
		check.Message = fmt.Sprintf(
			"module %s contract digest %s does not match consumed digest %s",
			contract.Module, exposed.Digest, contract.Digest,
		)
		return check
	}
	check.Status = ContractCheckOK
	return check
}

// firstContractViolation returns the message of the first unresolved contract
// violation, or "" when every check passed, was skipped, or drifted onto a
// compatible newer host.
func firstContractViolation(checks []ContractCheck) string {
	for _, check := range checks {
		if check.Status == ContractCheckViolation {
			return check.Message
		}
	}
	return ""
}

func loadPublicationInventory(
	ctx context.Context,
	workspace *resources.Workspace,
	request *PublishRequest,
	rendered,
	pathRoot string,
) (Inventory, error) {
	// The render record is read before the tree is held to its own graph.
	// rendered is this environment's own working render (workingrender), so
	// another environment's render is never in reach: the path answers which
	// render this is. The record is still held to the request, so a tree that
	// was moved or copied there is named with the one command that lifts it
	// rather than validated, which would report whatever its layout disagrees
	// about ("unexpected unit object-storage") and hide which render this is.
	renderFirst := fmt.Sprintf("run `codefly deploy gitops render %s --env %s` first", request.Module, request.Environment)
	inventory, err := LoadInventory(rendered)
	if errors.Is(err, fs.ErrNotExist) {
		return Inventory{}, fmt.Errorf("module %s has never been rendered for environment %s (no %s): %s", request.Module, request.Environment, filepath.Join(rendered, InventoryFilename), renderFirst)
	}
	if err != nil {
		return Inventory{}, err
	}
	if inventory.Module != request.Module || inventory.Environment != request.Environment || inventory.Unit != "" {
		return Inventory{}, fmt.Errorf(
			"%s holds the render of module %q for environment %q (unit %q), not module %s for environment %s: %s",
			rendered, inventory.Module, inventory.Environment, inventory.Unit, request.Module, request.Environment, renderFirst,
		)
	}
	expectedOwnedPath := deliveryModulePath(pathRoot, request.Module)
	if inventory.OwnedPath != expectedOwnedPath {
		return Inventory{}, fmt.Errorf("render inventory owns path %q, expected %q: %s", inventory.OwnedPath, expectedOwnedPath, renderFirst)
	}
	// Whose render this is, then whether that render still stands: a render
	// that failed or was interrupted left an earlier tree here, and a render
	// of a composition whose pins have moved since is of another composition.
	if err := holdRenderRecord(workspace, request.Module, request.Environment); err != nil {
		return Inventory{}, err
	}
	if err := ValidateRenderedTree(rendered, "", true); err != nil {
		return Inventory{}, fmt.Errorf("validate promotable render: %w", err)
	}
	if inventoryHasSolutionUnits(&inventory) {
		if err := validateSolutionUnits(request.Module, inventory.Units); err != nil {
			return Inventory{}, err
		}
		return inventory, nil
	}
	if err := validateModuleUnits(
		ctx,
		workspace,
		request.Module,
		request.Environment,
		inventory.Units,
	); err != nil {
		return Inventory{}, err
	}
	return inventory, nil
}

// inventoryHasSolutionUnits reports whether a publication carries solution units.
// A solution owns its own unit graph and Argo transport, so it is published
// without a service-module resource to cross-check against.
func inventoryHasSolutionUnits(inventory *Inventory) bool {
	for idx := range inventory.Units {
		unit := &inventory.Units[idx]
		if unit.Kind == UnitKindSolution {
			return true
		}
	}
	return false
}

// validateSolutionUnits checks a solution publication's unit graph. A solution's
// units are defined by the executor's render, not by a workspace module, so the
// only invariants to enforce are that every rendered unit is a solution unit of
// the published module — no service units smuggled in, no foreign module.
func validateSolutionUnits(moduleName string, units []InventoryUnit) error {
	for idx := range units {
		unit := &units[idx]
		if unit.Kind != UnitKindSolution {
			return fmt.Errorf("solution publication contains non-solution unit %q of kind %q", unit.Name, unit.Kind)
		}
		if unit.Module != moduleName {
			return fmt.Errorf("rendered solution unit %q belongs to module %q, expected %q", unit.Name, unit.Module, moduleName)
		}
	}
	return nil
}

// publicationGeneratesBootstrap reports whether the CLI owns Argo bootstrap
// generation for this publication. A solution renders its transport through the
// CLI exactly like an agent-backed module; a plain service module without an
// agent instead ships a pre-rendered bootstrap in its own tree.
func publicationGeneratesBootstrap(ctx context.Context, workspace *resources.Workspace, moduleName string, inventory *Inventory) (bool, error) {
	if inventoryHasSolutionUnits(inventory) {
		return true, nil
	}
	module, err := workspace.LoadModuleFromName(ctx, moduleName)
	if err != nil {
		return false, fmt.Errorf("load rendered module %q: %w", moduleName, err)
	}
	return module.Agent != nil, nil
}

func validateModuleUnits(
	ctx context.Context,
	workspace *resources.Workspace,
	moduleName string,
	environment string,
	rendered []InventoryUnit,
) error {
	module, err := workspace.LoadModuleFromName(ctx, moduleName)
	if err != nil {
		return fmt.Errorf("load rendered module %q: %w", moduleName, err)
	}
	selectedEnvironment, err := orchestration.SelectEnvironment(workspace, environment)
	if err != nil {
		return err
	}
	declared := make([]string, 0, len(module.ServiceReferences))
	for _, reference := range module.ServiceReferences {
		// An excluded service is rendered as no unit; a unit for it is the
		// mismatch below.
		if selectedEnvironment.Excludes(moduleName, reference.Name) {
			continue
		}
		declared = append(declared, reference.Name)
	}
	sort.Strings(declared)
	actual := make([]string, 0, len(rendered))
	for idx := range rendered {
		unit := &rendered[idx]
		if unit.Module != moduleName {
			return fmt.Errorf("rendered unit %q belongs to module %q, expected %q", unit.Name, unit.Module, moduleName)
		}
		if selectedEnvironment.Excludes(moduleName, unit.Name) {
			return fmt.Errorf("rendered unit %q is a service environment %q excludes (exclude-services); render %s again", unit.Name, environment, moduleName)
		}
		_, expectedManaged := selectedEnvironment.ManagedService(moduleName, unit.Name)
		if unit.Managed != expectedManaged {
			return fmt.Errorf("rendered unit %q managed state differs from environment %q", unit.Name, environment)
		}
		actual = append(actual, unit.Name)
	}
	sort.Strings(actual)
	if len(actual) != len(declared) {
		return fmt.Errorf("rendered unit graph %v differs from module service graph %v", actual, declared)
	}
	for index := range declared {
		if actual[index] != declared[index] {
			return fmt.Errorf("rendered unit graph %v differs from module service graph %v", actual, declared)
		}
	}
	return nil
}

func prepareServicePublication(
	ctx context.Context,
	repo string,
	target string,
	targetPath string,
	rendered string,
	renderedInventory *Inventory,
	generateBootstrap bool,
	environment string,
	config *repositoryConfig,
	publishSnapshot bool,
	localFetchHost string,
	publication *deliveryPublication,
) (string, Inventory, error) {
	snapshot, err := prepareServiceSnapshot(
		ctx,
		repo,
		target,
		targetPath,
		rendered,
		renderedInventory,
		environment,
		publishSnapshot,
		publication,
	)
	if err != nil {
		return "", Inventory{}, err
	}
	delivery := snapshot.delivery
	if generateBootstrap {
		if err = generateArgoBootstrap(
			ctx,
			config,
			target,
			targetPath,
			renderedInventory,
			environment,
			snapshot.revision,
			localFetchHost,
		); err != nil {
			return "", Inventory{}, err
		}
	} else {
		renderedBootstrap := filepath.Join(rendered, "bootstrap")
		if info, statErr := os.Stat(renderedBootstrap); statErr == nil && info.IsDir() {
			if err = copyTree(renderedBootstrap, filepath.Join(target, "bootstrap")); err != nil {
				return "", Inventory{}, fmt.Errorf("stage rendered bootstrap: %w", err)
			}
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return "", Inventory{}, fmt.Errorf("inspect rendered bootstrap: %w", statErr)
		}
	}
	if err = verifyServiceSnapshotBinding(ctx, repo, snapshot.revision, snapshot.servicePaths); err != nil {
		return "", Inventory{}, err
	}
	if err = validateBootstrapRevision(filepath.Join(target, "bootstrap"), snapshot.revision); err != nil {
		return "", Inventory{}, err
	}
	if generateBootstrap {
		if err = validateBootstrapUnits(
			filepath.Join(target, "bootstrap"),
			targetPath,
			renderedInventory,
			environment,
		); err != nil {
			return "", Inventory{}, err
		}
	}

	options := &RenderOptions{
		Module:                        renderedInventory.Module,
		UnitNames:                     snapshot.services,
		OwnedPath:                     targetPath,
		ModulePath:                    renderedInventory.ModulePath,
		Units:                         renderedInventory.Units,
		Package:                       renderedInventory.Package,
		Pin:                           renderedInventory.Pin,
		Environment:                   renderedInventory.Environment,
		Namespace:                     renderedInventory.Namespace,
		AppProject:                    renderedInventory.AppProject,
		Promotable:                    true,
		CheckUnitDirectories:          true,
		ModuleManifestPath:            renderedInventory.ModuleManifestPath,
		MeshPath:                      renderedInventory.MeshPath,
		MeshPosture:                   renderedInventory.MeshPosture,
		HostsDelivery:                 renderedInventory.HostsDelivery,
		Delivered:                     delivery,
		WorkspaceConfigurationDigests: renderedInventory.WorkspaceConfigurationDigests,
		// The mesh edges are the render's record of the composition's reach;
		// a publication carries them unchanged, or the cell's applier reads
		// an inventory that admits nothing.
		MeshEdges: renderedInventory.MeshEdges,
	}
	if _, err = validateTree(target, options); err != nil {
		return "", Inventory{}, fmt.Errorf("validate generated publication: %w", err)
	}
	finalInventory, err := buildInventory(target, options)
	if err != nil {
		return "", Inventory{}, err
	}
	if err := writeCanonicalInventory(filepath.Join(target, InventoryFilename), &finalInventory); err != nil {
		return "", Inventory{}, err
	}
	if err := ValidateRenderedTree(target, renderedInventory.AppProject, true); err != nil {
		return "", Inventory{}, fmt.Errorf("validate generated publication inventory: %w", err)
	}
	return snapshot.revision, finalInventory, nil
}

type serviceSnapshotPreparation struct {
	revision     string
	services     []string
	servicePaths []string
	// delivery is what the snapshot's delivery overlays settled to.
	delivery *InventoryDelivery
}

func prepareServiceSnapshot(
	ctx context.Context,
	repo,
	target,
	targetPath,
	rendered string,
	renderedInventory *Inventory,
	environment string,
	publishSnapshot bool,
	publication *deliveryPublication,
) (serviceSnapshotPreparation, error) {
	moduleName := renderedInventory.Module
	unitDirs, dirErr := inventoryUnitDirectories(renderedInventory)
	if dirErr != nil {
		return serviceSnapshotPreparation{}, dirErr
	}
	if len(unitDirs) == 0 {
		return serviceSnapshotPreparation{}, fmt.Errorf("rendered module contains no unit snapshot")
	}
	servicePaths := make([]string, 0, len(unitDirs))
	for _, directory := range unitDirs {
		renderedUnitDir := filepath.Join(rendered, directory)
		if info, statErr := os.Stat(renderedUnitDir); statErr != nil || !info.IsDir() {
			return serviceSnapshotPreparation{}, fmt.Errorf("rendered module contains no %s snapshot", directory)
		}
		unitPath := filepath.ToSlash(filepath.Join(targetPath, directory))
		if err := replaceCloneTree(renderedUnitDir, repo, unitPath); err != nil {
			return serviceSnapshotPreparation{}, fmt.Errorf("stage rendered %s: %w", directory, err)
		}
		servicePaths = append(servicePaths, unitPath)
	}
	if renderedInventory.ModulePath != "" {
		renderedModule := filepath.Join(rendered, filepath.FromSlash(renderedInventory.ModulePath))
		modulePath := filepath.ToSlash(filepath.Join(targetPath, renderedInventory.ModulePath))
		if err := replaceCloneTree(renderedModule, repo, modulePath); err != nil {
			return serviceSnapshotPreparation{}, fmt.Errorf("stage rendered module resources: %w", err)
		}
	}
	// The namespace's mesh posture is part of the immutable snapshot: its own
	// Argo Application reads it at the snapshot revision like a unit's, and
	// the STRICT mTLS it requires is what makes the delivered mesh edges
	// enforceable (mesh_posture.go). Staged like a unit, and held to the
	// snapshot like one.
	if renderedInventory.MeshPath != "" {
		renderedMesh := filepath.Join(rendered, filepath.FromSlash(renderedInventory.MeshPath))
		meshPath := filepath.ToSlash(filepath.Join(targetPath, renderedInventory.MeshPath))
		if err := replaceCloneTree(renderedMesh, repo, meshPath); err != nil {
			return serviceSnapshotPreparation{}, fmt.Errorf("stage rendered mesh posture: %w", err)
		}
		servicePaths = append(servicePaths, meshPath)
	}
	if _, err := gitCommand(ctx, repo, append([]string{"add", "-A", "--"}, servicePaths...)...); err != nil {
		return serviceSnapshotPreparation{}, err
	}
	existingSnapshot, err := existingServiceSnapshot(ctx, repo, moduleName, environment, filepath.Join(target, "bootstrap"))
	if err != nil {
		return serviceSnapshotPreparation{}, err
	}
	if err = removePublicationRemainder(target, unitDirs, renderedInventory.MeshPath != ""); err != nil {
		return serviceSnapshotPreparation{}, err
	}
	// The delivery documents are part of the snapshot: every Application the
	// bootstrap stamps reads the ONE immutable snapshot revision, the delivery
	// Applications included, so the overlays they read must be in it. They
	// were once staged after the snapshot was committed, which left every
	// delivery Application pointing at a revision where its path did not
	// exist. Settled here, against the base branch, before the commit.
	delivery, err := stageAndSettleDelivery(ctx, repo, target, targetPath, rendered, renderedInventory, environment, publication)
	if err != nil {
		return serviceSnapshotPreparation{}, err
	}
	serviceNames := inventoryUnitNames(renderedInventory.Units)
	snapshotOptions := &RenderOptions{
		Module:             renderedInventory.Module,
		UnitNames:          serviceNames,
		OwnedPath:          targetPath,
		ModulePath:         renderedInventory.ModulePath,
		Units:              renderedInventory.Units,
		Package:            renderedInventory.Package,
		Pin:                renderedInventory.Pin,
		Environment:        renderedInventory.Environment,
		Namespace:          renderedInventory.Namespace,
		AppProject:         renderedInventory.AppProject,
		Promotable:         true,
		ModuleManifestPath: renderedInventory.ModuleManifestPath,
		MeshPath:           renderedInventory.MeshPath,
		MeshPosture:        renderedInventory.MeshPosture,
		HostsDelivery:      renderedInventory.HostsDelivery,
		Delivered:          delivery,
		MeshEdges:          renderedInventory.MeshEdges,
	}
	snapshotInventory, err := buildInventory(target, snapshotOptions)
	if err != nil {
		return serviceSnapshotPreparation{}, err
	}
	if err = writeCanonicalInventory(filepath.Join(target, InventoryFilename), &snapshotInventory); err != nil {
		return serviceSnapshotPreparation{}, fmt.Errorf("write service snapshot inventory: %w", err)
	}
	if err = ValidateServiceSnapshot(target); err != nil {
		return serviceSnapshotPreparation{}, fmt.Errorf("validate service snapshot: %w", err)
	}
	if _, err = gitCommand(ctx, repo, "add", "-A", "--", targetPath); err != nil {
		return serviceSnapshotPreparation{}, err
	}
	snapshotChanged := existingSnapshot == ""
	if !snapshotChanged {
		snapshotChanges, diffErr := stagedPathsSince(ctx, repo, existingSnapshot, targetPath)
		if diffErr != nil {
			return serviceSnapshotPreparation{}, diffErr
		}
		snapshotChanged = len(snapshotChanges) > 0
	}
	lineageMissing := false
	if existingSnapshot != "" {
		lineageMissing, err = snapshotLineageMissing(ctx, repo, existingSnapshot)
		if err != nil {
			return serviceSnapshotPreparation{}, err
		}
	}
	snapshotRevision := existingSnapshot
	if snapshotChanged || lineageMissing {
		snapshotRevision, err = commitServiceSnapshot(ctx, repo, moduleName, environment, existingSnapshot)
		if err != nil {
			return serviceSnapshotPreparation{}, err
		}
	}
	if publishSnapshot {
		if err := publishServiceSnapshot(ctx, repo, moduleName, environment, snapshotRevision, publication); err != nil {
			return serviceSnapshotPreparation{}, err
		}
	}
	return serviceSnapshotPreparation{
		revision:     snapshotRevision,
		services:     serviceNames,
		servicePaths: servicePaths,
		delivery:     delivery,
	}, nil
}

func verifyServiceSnapshotBinding(ctx context.Context, repo, snapshotRevision string, servicePaths []string) error {
	if _, err := gitCommand(ctx, repo, append([]string{"add", "-A", "--"}, servicePaths...)...); err != nil {
		return err
	}
	changed, err := stagedPathsSince(ctx, repo, snapshotRevision, servicePaths...)
	if err != nil {
		return err
	}
	if len(changed) > 0 {
		return fmt.Errorf("module generation changed immutable service snapshot files %v", changed)
	}
	return nil
}

func writeCanonicalInventory(path string, inventory *Inventory) error {
	data, err := canonicalInventory(inventory)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write render inventory: %w", err)
	}
	return nil
}

func canonicalInventory(inventory *Inventory) ([]byte, error) {
	data, err := json.MarshalIndent(inventory, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode render inventory: %w", err)
	}
	return append(data, '\n'), nil
}

func inventoryUnitNames(units []InventoryUnit) []string {
	names := make([]string, 0, len(units))
	for idx := range units {
		unit := &units[idx]
		if unit.Path != "" {
			names = append(names, unit.Name)
		}
	}
	sort.Strings(names)
	return names
}

// inventoryUnitDirectories returns the distinct, sorted render subdirectories
// holding the inventory's rendered units. It replaces the hardcoded "services"
// directory throughout the publication and observation paths so a new unit kind
// (registered in unitDirectory) flows through staging, pruning, and the
// immutability check without further edits.
func inventoryUnitDirectories(inventory *Inventory) ([]string, error) {
	seen := make(map[string]struct{})
	for idx := range inventory.Units {
		unit := &inventory.Units[idx]
		if unit.Path == "" {
			continue
		}
		directory, ok := unitDirectory(unit.Kind)
		if !ok {
			return nil, fmt.Errorf("inventory unit %s has unknown kind %q", unit.Name, unit.Kind)
		}
		seen[directory] = struct{}{}
	}
	directories := make([]string, 0, len(seen))
	for directory := range seen {
		directories = append(directories, directory)
	}
	sort.Strings(directories)
	return directories, nil
}

func existingServiceSnapshot(
	ctx context.Context,
	repo,
	module,
	environment,
	bootstrapRoot string,
) (string, error) {
	remoteRef := "refs/remotes/origin/" + serviceSnapshotBranch(module, environment)
	revision, err := gitCommand(ctx, repo, "for-each-ref", "--format=%(objectname)", remoteRef)
	if err != nil {
		return "", err
	}
	if revision != "" {
		return gitCommand(ctx, repo, "rev-parse", revision+"^{commit}")
	}
	return bootstrapRevision(bootstrapRoot)
}

func snapshotLineageMissing(ctx context.Context, repo, snapshot string) (bool, error) {
	if _, err := gitCommand(ctx, repo, "merge-base", "--is-ancestor", snapshot, "HEAD"); err == nil {
		return false, nil
	}
	if _, err := gitCommand(ctx, repo, "cat-file", "-e", snapshot+"^{commit}"); err != nil {
		return false, fmt.Errorf("resolve previous service snapshot %s: %w", snapshot, err)
	}
	return true, nil
}

func commitServiceSnapshot(ctx context.Context, repo, module, environment, previousSnapshot string) (string, error) {
	head, err := gitCommand(ctx, repo, "rev-parse", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	parents := []string{head}
	if previousSnapshot != "" {
		missing, lineageErr := snapshotLineageMissing(ctx, repo, previousSnapshot)
		if lineageErr != nil {
			return "", lineageErr
		}
		if missing {
			parents = append(parents, previousSnapshot)
		}
	}
	var timestamp int64
	for _, parent := range parents {
		rawTimestamp, showErr := gitCommand(ctx, repo, "show", "-s", "--format=%ct", parent)
		if showErr != nil {
			return "", showErr
		}
		parentTimestamp, parseErr := strconv.ParseInt(rawTimestamp, 10, 64)
		if parseErr != nil {
			return "", fmt.Errorf("parse parent commit timestamp %q: %w", rawTimestamp, parseErr)
		}
		if parentTimestamp > timestamp {
			timestamp = parentTimestamp
		}
	}
	tree, err := gitCommand(ctx, repo, "write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", tree}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	args = append(args, "-m", fmt.Sprintf("Snapshot %s services for %s", module, environment))
	date := fmt.Sprintf("@%d +0000", timestamp+1)
	revision, err := gitCommandWithEnv(
		ctx,
		repo,
		[]string{
			"GIT_AUTHOR_NAME=Codefly GitOps",
			"GIT_AUTHOR_EMAIL=gitops@codefly.dev",
			"GIT_COMMITTER_NAME=Codefly GitOps",
			"GIT_COMMITTER_EMAIL=gitops@codefly.dev",
			"GIT_AUTHOR_DATE=" + date,
			"GIT_COMMITTER_DATE=" + date,
		},
		args...,
	)
	if err != nil {
		return "", fmt.Errorf("create immutable service snapshot: %w", err)
	}
	if _, err := gitCommand(ctx, repo, "reset", "--soft", revision); err != nil {
		return "", err
	}
	return revision, nil
}

func publishServiceSnapshot(ctx context.Context, repo, module, environment, revision string, publication *deliveryPublication) error {
	snapshotBranch := serviceSnapshotBranch(module, environment)
	if publication.localRepository != nil {
		return publication.localRepository.publishRef(ctx, publication.repositoryURL, repo, revision, "refs/heads/"+snapshotBranch)
	}
	refspec := revision + ":refs/heads/" + snapshotBranch
	if _, err := gitCommand(ctx, repo, "push", "--porcelain", "--", "origin", refspec); err != nil {
		return fmt.Errorf("publish immutable service snapshot without force: %w", err)
	}
	return verifyServiceSnapshotRef(ctx, repo, snapshotBranch, revision)
}

func verifyServiceSnapshotRef(ctx context.Context, repo, snapshotBranch, revision string) error {
	remote, err := gitCommand(ctx, repo, "ls-remote", "--exit-code", "--refs", "origin", "refs/heads/"+snapshotBranch)
	if err != nil {
		return fmt.Errorf("verify immutable service snapshot: %w", err)
	}
	fields := strings.Fields(remote)
	if len(fields) != 2 || fields[0] != revision {
		return fmt.Errorf("service snapshot ref resolved to %q, expected %s", remote, revision)
	}
	return nil
}

func serviceSnapshotBranch(module, environment string) string {
	return "codefly/snapshot-" + sanitizeRef(module) + "-" + sanitizeRef(environment)
}

// removePublicationRemainder clears everything the publication did not stage.
//
// keepMesh is whether THIS publication delivers the namespace's mesh posture
// layer. It is a parameter rather than an unconditional keep because the layer
// has to be retirable: a cell taken off the mesh — the environment's host
// block removed — renders no mesh/ directory, and a kept one would leave the
// namespace-wide STRICT policy applied by an Argo Application the bootstrap no
// longer stamps, with nothing in the publication able to remove it. The
// delivery directories above are kept whole for the opposite reason: they hold
// every environment's delivered overlay and a publish stages its own only.
func removePublicationRemainder(target string, unitDirs []string, keepMesh bool) error {
	keep := map[string]struct{}{moduleBundleDir: {}, moduleManifestDir: {}}
	if keepMesh {
		keep[meshPostureDir] = struct{}{}
	}
	for _, directory := range unitDirs {
		keep[directory] = struct{}{}
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, ok := keep[entry.Name()]; ok {
			continue
		}
		if err := os.RemoveAll(filepath.Join(target, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func bootstrapRevision(root string) (string, error) {
	revision := ""
	err := walkBootstrapApplications(root, func(_, current, _ string) error {
		if revision == "" {
			revision = current
			return nil
		}
		if current != revision {
			return fmt.Errorf("bootstrap Applications use different snapshot revisions %s and %s", revision, current)
		}
		return nil
	})
	return revision, err
}

func validateBootstrapRevision(root, expected string) error {
	return walkBootstrapApplications(root, func(path, revision, _ string) error {
		if revision != expected {
			return fmt.Errorf("bootstrap Application %s targets revision %q, expected service snapshot %s", path, revision, expected)
		}
		return nil
	})
}

func validateBootstrapUnits(root, targetPath string, inventory *Inventory, environment string) error {
	expected := make(map[string]struct{}, len(inventory.Units)+1)
	if inventory.ModulePath != "" {
		path := filepath.ToSlash(filepath.Join(targetPath, inventory.ModulePath, "overlays", environment))
		expected[path] = struct{}{}
	}
	for idx := range inventory.Units {
		unit := &inventory.Units[idx]
		if unit.Path == "" {
			continue
		}
		path := filepath.ToSlash(filepath.Join(targetPath, unit.Path, "overlays", environment))
		expected[path] = struct{}{}
	}
	if inventory.ModuleManifestPath != "" {
		expected[filepath.ToSlash(filepath.Join(targetPath, inventory.ModuleManifestPath, "overlays", environment))] = struct{}{}
	}
	if inventory.MeshPath != "" {
		expected[filepath.ToSlash(filepath.Join(targetPath, inventory.MeshPath, "overlays", environment))] = struct{}{}
	}
	err := walkBootstrapApplications(root, func(path, _ string, sourcePath string) error {
		if _, exists := expected[sourcePath]; !exists {
			return fmt.Errorf("bootstrap Application %s targets unit path %q outside the rendered unit graph", path, sourcePath)
		}
		delete(expected, sourcePath)
		return nil
	})
	if err != nil {
		return err
	}
	if len(expected) > 0 {
		missing := make([]string, 0, len(expected))
		for path := range expected {
			missing = append(missing, path)
		}
		sort.Strings(missing)
		return fmt.Errorf("module bootstrap is missing Applications for service paths %v", missing)
	}
	return nil
}

func walkBootstrapApplications(root string, visit func(path, revision, sourcePath string) error) error {
	info, err := os.Stat(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("module bootstrap is not a directory")
	}
	return walkRegularFiles(root, func(_, relative string, _ os.FileInfo) error {
		extension := strings.ToLower(filepath.Ext(relative))
		if extension != yamlExtension && extension != ymlExtension && extension != jsonExtension {
			return nil
		}
		data, err := readWithin(root, relative)
		if err != nil {
			return err
		}
		manifests, _, err := decodeYAML(relative, data)
		if err != nil {
			return err
		}
		for _, item := range manifests {
			if item.group != argoAPIGroup {
				continue
			}
			switch item.kind {
			case kindApplication:
				spec, _ := item.value["spec"].(map[string]any)
				source, _ := spec["source"].(map[string]any)
				revision, _ := source["targetRevision"].(string)
				sourcePath, _ := source["path"].(string)
				if !gitObjectPattern.MatchString(revision) {
					return fmt.Errorf("bootstrap Application %s has non-immutable target revision %q", item.path, revision)
				}
				if err := visit(item.path, revision, sourcePath); err != nil {
					return err
				}
			case kindApplicationSet:
				if err := visitApplicationSet(item, visit); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// visitApplicationSet reports the ApplicationSet as one bootstrap Application per
// promotable component (module resources + services). Every stamped Application
// shares the immutable snapshot revision pinned in the template source, so the
// bootstrap revision and service-graph coverage checks read the ApplicationSet the
// same way they read the per-service Applications it replaced.
func visitApplicationSet(item manifest, visit func(path, revision, sourcePath string) error) error {
	spec, _ := item.value["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	templateSpec, _ := template["spec"].(map[string]any)
	source, _ := templateSpec["source"].(map[string]any)
	revision, _ := source["targetRevision"].(string)
	if !gitObjectPattern.MatchString(revision) {
		return fmt.Errorf("bootstrap ApplicationSet %s has non-immutable target revision %q", item.path, revision)
	}
	for _, sourcePath := range applicationSetComponentPaths(spec) {
		if err := visit(item.path, revision, sourcePath); err != nil {
			return err
		}
	}
	return nil
}

// applicationSetComponentPaths returns each distinct component overlay the
// ApplicationSet stamps. The overlay list generator is repeated once per tenant
// matrix, so paths are de-duplicated to a single occurrence per overlay.
func applicationSetComponentPaths(spec map[string]any) []string {
	seen := map[string]struct{}{}
	var paths []string
	generators, _ := spec["generators"].([]any)
	for _, raw := range generators {
		generator, _ := raw.(map[string]any)
		matrix, _ := generator["matrix"].(map[string]any)
		inner, _ := matrix["generators"].([]any)
		for _, rawInner := range inner {
			nested, _ := rawInner.(map[string]any)
			list, _ := nested["list"].(map[string]any)
			elements, _ := list["elements"].([]any)
			for _, rawElement := range elements {
				element, _ := rawElement.(map[string]any)
				overlay, ok := element["overlay"].(string)
				if !ok || overlay == "" {
					continue
				}
				if _, dup := seen[overlay]; dup {
					continue
				}
				seen[overlay] = struct{}{}
				paths = append(paths, overlay)
			}
		}
	}
	return paths
}

func validatePublishRequest(workspace *resources.Workspace, request *PublishRequest) error {
	if request == nil || request.Module == "" || request.Environment == "" {
		return fmt.Errorf("module and environment are required")
	}
	if workspace == nil {
		return fmt.Errorf("workspace is required")
	}
	if err := validatePathComponent("module", request.Module); err != nil {
		return err
	}
	if err := validatePathComponent("environment", request.Environment); err != nil {
		return err
	}
	environment, err := orchestration.SelectEnvironment(workspace, request.Environment)
	if err != nil {
		return err
	}
	if request.Local && !environment.IsK3d() {
		return fmt.Errorf("local GitOps qualification requires a k3d environment, got %q", request.Environment)
	}
	return nil
}

func prepareRollback(ctx context.Context, workspace *resources.Workspace, request *RollbackRequest, publishSnapshot bool, expected ...*LocalRepositoryIdentity) (*preparedRepository, string, error) {
	if request == nil {
		return nil, "", fmt.Errorf("rollback request is required")
	}
	normalized := *request
	normalized.ToRevision = strings.ToLower(strings.TrimSpace(normalized.ToRevision))
	request = &normalized
	if request.ToRevision == "" {
		return nil, "", fmt.Errorf("rollback target revision is required")
	}
	if !gitObjectPattern.MatchString(request.ToRevision) {
		return nil, "", fmt.Errorf("rollback target must be an exact Git object ID")
	}
	if err := validatePublishRequest(workspace, &request.PublishRequest); err != nil {
		return nil, "", err
	}
	if err := rejectUnboundPublication(ctx, workspace, request.Module); err != nil {
		return nil, "", err
	}
	if err := requireReviewedRevision(workspace.Dir(), request.Module, request.Environment, request.ToRevision); err != nil {
		return nil, "", err
	}
	config, _, _, _, err := resolveGitops(workspace, request.Environment, request.Local)
	if err != nil {
		return nil, "", err
	}
	temp, err := os.MkdirTemp("", "codefly-gitops-revision-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(temp)
	if _, err = gitCommand(ctx, temp, "clone", "--quiet", "--no-checkout", "--", config.RepoURL, "repo"); err != nil {
		return nil, "", err
	}
	revision, err := gitCommand(ctx, filepath.Join(temp, "repo"), "rev-parse", request.ToRevision+"^{commit}")
	if err != nil {
		return nil, "", fmt.Errorf("resolve rollback revision: %w", err)
	}
	prepared, err := preparePublish(ctx, workspace, &request.PublishRequest, revision, publishSnapshot, expected...)
	if err != nil {
		return nil, "", err
	}
	prepared.plan.ID, err = publishPlanID(&prepared.plan, revision)
	if err != nil {
		prepared.cleanup()
		return nil, "", err
	}
	return prepared, revision, nil
}

func requireReviewedRevision(root, module, environment, revision string) error {
	directory := filepath.Join(root, ".codefly", "gitops", "evidence")
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("load reviewed promotion evidence: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != jsonExtension {
			continue
		}
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			return fmt.Errorf("read reviewed promotion evidence: %w", err)
		}
		var evidence Evidence
		if err := json.Unmarshal(data, &evidence); err != nil {
			return fmt.Errorf("decode reviewed promotion evidence %s: %w", entry.Name(), err)
		}
		reviewed := evidence.Review.State == "MERGED" && evidence.Review.ReviewDecision == approvedReviewDecision ||
			evidence.Review.State == "LOCAL_REVIEW_REF" && evidence.Review.ReviewDecision == "LOCAL_QUALIFIED"
		if evidence.SchemaVersion == EvidenceSchemaVersion && evidence.Module == module && evidence.Environment == environment &&
			evidence.Health == healthyStatus && reviewed &&
			evidence.SignedCommit == revision {
			return nil
		}
	}
	return fmt.Errorf("rollback target %s has no reviewed Healthy promotion evidence", revision)
}

// gitIsAncestor reports whether ancestor is reachable from descendant.
func gitIsAncestor(ctx context.Context, repo, ancestor, descendant string) bool {
	_, err := gitCommand(ctx, repo, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// promoteLocally is the local promotion a self-promoting plan makes once its
// signed commit is pushed: it fast-forwards the base branch of the local
// delivery repository the environment declares to that commit — that exact
// repository on disk, never a hosted one, never forced — and only for a
// delivery that is signed (or declares no document at all), since the
// developer's checked signature is the approval.
//
// It does not push through "origin": a push resolves its destination through
// whatever git configuration is in force (url.<base>.insteadOf and
// pushInsteadOf from the global, system or GIT_CONFIG_* environment
// configuration), and a rewritten destination would be advanced without
// review while the declared one stayed put. So the declared repository is
// resolved to its path and acted on DIRECTLY, by a git that reads no
// configuration but that repository's own (isolatedGit): the commit is
// fetched into it from the publication checkout, held to descend from the
// base the plan settled against, and the base ref is moved by a
// compare-and-swap on that base — a concurrent promotion between the plan and
// this step fails it rather than being overwritten — then read back from that
// same repository.
func promoteLocally(ctx context.Context, prepared *preparedRepository, commit string) error {
	plan := &prepared.plan
	if plan.RepositorySlug != "" {
		return fmt.Errorf("a local promotion fast-forwards the CLI's local delivery repository only, and %s is a hosted one; its base branch moves by review", plan.Repository)
	}
	if plan.Delivery != nil && len(plan.Delivery.Documents) > 0 && !plan.Delivery.Signed {
		return fmt.Errorf("a local promotion is the developer's signed publish, and this delivery is unsigned; nothing is promoted")
	}
	if plan.LocalRepository == nil {
		return fmt.Errorf("a local promotion acts on the repository its plan was bound to, and this plan bound none")
	}
	return plan.LocalRepository.advance(ctx, plan.Repository, prepared.dir, commit, "refs/heads/"+plan.BaseBranch, plan.BaseRevision)
}

// LocalRepositoryIdentity is the one repository on disk a local promotion is
// bound to: the path the declared repository resolved to, and the
// filesystem identity (device and inode) of that directory when it was bound.
// Both are in the plan, so a publish executing a plan whose repository was
// replaced is a stale plan, and the promotion re-checks both before and after
// it writes.
type LocalRepositoryIdentity struct {
	Path   string `json:"path"`
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// bindLocalRepository resolves the declared repository and reads its
// filesystem identity.
func bindLocalRepository(ctx context.Context, declared string) (*LocalRepositoryIdentity, error) {
	resolved, err := localRepositoryPath(ctx, declared)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("read the identity of the local delivery repository %s: %w", resolved, err)
	}
	device, inode, ok := fileIdentity(info)
	if !ok {
		return nil, fmt.Errorf("a local promotion binds the repository by its filesystem identity, which this platform does not report for %s", resolved)
	}
	return &LocalRepositoryIdentity{Path: resolved, Device: device, Inode: inode}, nil
}

// verify holds the declared repository to the bound one: it must still
// resolve to the same path, and that path must still be the same directory.
func (bound *LocalRepositoryIdentity) verify(ctx context.Context, declared string) error {
	current, err := bindLocalRepository(ctx, declared)
	if err != nil {
		return fmt.Errorf("the local delivery repository the plan was bound to (%s) can no longer be read: %w", bound.Path, err)
	}
	if *current != *bound {
		return fmt.Errorf("the local delivery repository changed since the plan was bound to it: %q now reaches %s (device %d, inode %d), and the plan was bound to %s (device %d, inode %d); nothing is promoted — plan again", declared, current.Path, current.Device, current.Inode, bound.Path, bound.Device, bound.Inode)
	}
	return nil
}

// localRepositoryPath resolves the declared local delivery repository —
// a file:// URL or an absolute path — to the bare repository on disk.
func localRepositoryPath(ctx context.Context, declared string) (string, error) {
	path := declared
	if strings.Contains(declared, "://") {
		parsed, err := url.Parse(declared)
		if err != nil || parsed.Scheme != "file" || parsed.Host != "" && parsed.Host != "localhost" {
			return "", fmt.Errorf("a local promotion acts on a repository on this machine, and %q is not a file:// URL", declared)
		}
		path = parsed.Path
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("the local delivery repository %q is not an absolute path", declared)
	}
	// Resolved the way the filesystem traverses it — every symbolic link
	// followed in turn, ".." taken from where the link led — never cleaned
	// lexically: "alias/../manifests.git" through a directory link names
	// the link target's sibling, which is the repository git itself opened
	// for every other step of this publish, while a lexical clean names
	// another one beside the link.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve the local delivery repository %q: %w", declared, err)
	}
	bare, err := isolatedGit(ctx, resolved, "rev-parse", "--is-bare-repository")
	if err != nil || bare != "true" {
		return "", fmt.Errorf("the local delivery repository %s (resolved from %q) is not a bare git repository (%v)", resolved, declared, err)
	}
	return resolved, nil
}

// isolatedGit runs git against one repository with no configuration but that
// repository's own: no global or system configuration, no GIT_* variable from
// this process (GIT_CONFIG_COUNT/KEY/VALUE and GIT_CONFIG_PARAMETERS inject
// configuration; GIT_DIR and friends redirect it), no prompt, and file the
// only transport it may use.
func isolatedGit(ctx context.Context, repository string, args ...string) (string, error) {
	full := append([]string{"-c", "protocol.allow=never", "-c", "protocol.file.allow=always", "--git-dir", "."}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = repository
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "GIT_") {
			cmd.Env = append(cmd.Env, variable)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), message)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func commitAndPublish(ctx context.Context, workspace *resources.Workspace, prepared *preparedRepository, request *PublishRequest) (PublishResult, error) {
	message := strings.TrimSpace(request.CommitMessage)
	if message == "" {
		message = fmt.Sprintf("Promote %s to %s", request.Module, request.Environment)
	}
	// The release custody this command enforces is the delivered document's
	// signature, made above and verified by the release policy. Git's own
	// commit signature is a second statement about the same promotion, made by
	// whatever identity the shell's git holds: a workstation with one signs,
	// a hosted runner with none commits unsigned rather than failing, and the
	// result says which.
	signing, err := gitSigningConfigured(ctx, prepared.dir)
	if err != nil {
		return PublishResult{}, err
	}
	commit := prepared.plan.ExistingCommit
	if len(prepared.plan.Changed) > 0 {
		args := []string{"commit", "--allow-empty"}
		if signing {
			args = append(args, "-S")
		}
		args = append(args, "-m", message)
		if _, err = gitCommand(ctx, prepared.dir, args...); err != nil {
			return PublishResult{}, fmt.Errorf("create promotion commit: %w", err)
		}
		commit, err = gitCommand(ctx, prepared.dir, "rev-parse", "HEAD^{commit}")
		if err != nil {
			return PublishResult{}, err
		}
	}
	tree, err := gitCommand(ctx, prepared.dir, "rev-parse", commit+"^{tree}")
	if err != nil {
		return PublishResult{}, err
	}
	rawCommit, err := gitCommand(ctx, prepared.dir, "cat-file", "-p", commit)
	if err != nil {
		return PublishResult{}, err
	}
	signed := strings.Contains(rawCommit, "\ngpgsig ")
	if signing && !signed {
		return PublishResult{}, fmt.Errorf("promotion commit %s is not signed although git has a signing identity", commit)
	}
	if len(prepared.plan.Members) > 0 {
		if err = advertiseSnapshots(ctx, prepared); err != nil {
			return PublishResult{}, err
		}
	}
	// A local promotion also pushes an unchanged branch: one the base had
	// moved past restarts from the base, and the remote branch must follow
	// it (a fast-forward) before it is verified below.
	if prepared.plan.SelfPromotes {
		if err = prepared.plan.LocalRepository.publishRef(ctx, prepared.plan.Repository, prepared.dir, commit, "refs/heads/"+prepared.plan.PromotionBranch); err != nil {
			return PublishResult{}, err
		}
	} else if len(prepared.plan.Changed) > 0 {
		branchRef := "refs/heads/" + prepared.plan.PromotionBranch
		refspec := branchRef + ":" + branchRef
		push := []string{"push", "--porcelain", "--set-upstream"}
		if replaces := prepared.plan.ReplacesBranchRevision; replaces != "" {
			// The reviewed plan replaces a stale branch: only the exact tip it
			// reviewed is overwritten, and a branch that moved since refuses.
			push = append(push, "--force-with-lease="+branchRef+":"+replaces)
		}
		if _, err = gitCommand(ctx, prepared.dir, append(push, "--", "origin", refspec)...); err != nil {
			if prepared.plan.ReplacesBranchRevision != "" {
				return PublishResult{}, fmt.Errorf("replace stale promotion branch %s (leased at %s): %w", prepared.plan.PromotionBranch, prepared.plan.ReplacesBranchRevision, err)
			}
			return PublishResult{}, fmt.Errorf("push promotion branch without force: %w", err)
		}
	}
	remote, err := publicationRemoteRef(ctx, prepared, "refs/heads/"+prepared.plan.PromotionBranch)
	if err != nil {
		return PublishResult{}, fmt.Errorf("verify promotion branch: %w", err)
	}
	fields := strings.Fields(remote)
	if len(fields) < 2 || fields[0] != commit {
		return PublishResult{}, fmt.Errorf("promotion branch resolved to %q, expected %s", remote, commit)
	}
	prURL, prID, err := openOrUpdatePullRequest(ctx, prepared, request, commit)
	if err != nil {
		return PublishResult{}, err
	}
	if prepared.plan.SelfPromotes {
		if err = promoteLocally(ctx, prepared, commit); err != nil {
			return PublishResult{}, err
		}
	}
	result := PublishResult{
		Members: prepared.plan.Members, PlanID: prepared.plan.ID, Repository: prepared.plan.Repository, Path: prepared.plan.Path,
		BaseBranch: prepared.plan.BaseBranch, PromotionBranch: prepared.plan.PromotionBranch,
		RenderDigest: prepared.plan.RenderDigest, SnapshotRevision: prepared.plan.SnapshotRevision,
		Commit: commit, Tree: tree, Signed: signed,
		PullRequest: prURL, PullRequestID: prID,
		ContractChecks: prepared.plan.ContractChecks,
		Delivery:       prepared.plan.Delivery,
		Promoted:       prepared.plan.SelfPromotes,
	}
	if err := writeReceipt(workspace.Dir(), "publications", request.Module+"-"+request.Environment+jsonExtension, result); err != nil {
		return PublishResult{}, err
	}
	return result, nil
}

// clonePromotionRepository checks the promotion branch out of a fresh clone of
// the delivery repository. It returns the clone, its cleanup, the base
// revision, the revision of the promotion branch the publish continues (""
// when it starts from the base), and the tip of a stale promotion branch the
// publish replaces ("" when none).
func clonePromotionRepository(ctx context.Context, repository, baseBranch, promotionBranch string, selfPromotes bool, bound *LocalRepositoryIdentity) (string, func(), string, string, string, error) {
	temp, err := os.MkdirTemp("", "codefly-gitops-publish-")
	if err != nil {
		return "", nil, "", "", "", fmt.Errorf("create publication checkout: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(temp) }
	repo := filepath.Join(temp, "repo")
	if bound != nil {
		_, err = bound.git(ctx, repository, "clone", "--quiet", "--no-checkout", "--no-local", "--", repository, repo)
	} else {
		_, err = gitCommand(ctx, temp, "clone", "--quiet", "--no-checkout", "--", repository, repo)
	}
	if err != nil {
		cleanup()
		return "", nil, "", "", "", err
	}
	if _, err = gitCommand(ctx, repo, "check-ref-format", "--branch", baseBranch); err != nil {
		cleanup()
		return "", nil, "", "", "", fmt.Errorf("invalid configured GitOps branch %q: %w", baseBranch, err)
	}
	baseRef := "refs/remotes/origin/" + baseBranch
	baseRevision, err := gitCommand(ctx, repo, "rev-parse", baseRef+"^{commit}")
	if err != nil {
		cleanup()
		return "", nil, "", "", "", fmt.Errorf("resolve configured GitOps branch %q: %w", baseBranch, err)
	}
	if _, err = gitCommand(ctx, repo, "check-ref-format", "--branch", promotionBranch); err != nil {
		cleanup()
		return "", nil, "", "", "", fmt.Errorf("invalid promotion branch %q: %w", promotionBranch, err)
	}
	remoteRef := "refs/remotes/origin/" + promotionBranch
	branchRevision, branchErr := gitCommand(ctx, repo, "rev-parse", "--verify", remoteRef+"^{commit}")
	continues := branchErr == nil
	if continues && selfPromotes {
		// A local promotion continues from the last one: a promotion branch
		// the base already contains (this module's, or one another module's
		// promotion since moved past) starts again from the base, so the
		// commit made here fast-forwards both. One the base does not contain
		// is a promotion that never landed; it is continued when it descends
		// from the base and refused when the two diverged, since a
		// fast-forward can then never land it and nothing local is forced.
		if contained := gitIsAncestor(ctx, repo, branchRevision, baseRevision); contained {
			remoteRef, branchRevision = baseRef, baseRevision
		} else if !gitIsAncestor(ctx, repo, baseRevision, branchRevision) {
			cleanup()
			return "", nil, "", "", "", fmt.Errorf("local promotion branch %s carries commits the base branch %s does not, and %s has moved past it; a local promotion fast-forwards %s and never forces, so delete the stale branch in the local delivery repository and publish again", promotionBranch, baseBranch, baseBranch, baseBranch)
		}
	}
	var replacesRevision string
	if continues && !selfPromotes && !gitIsAncestor(ctx, repo, baseRevision, branchRevision) {
		// A reviewed promotion continues its branch only while the branch
		// contains the base. One that does not is stale — its pull request
		// was squash-merged and the branch kept, or the base moved past it —
		// and a commit on it would fork from an old base, so every file it
		// shares with the base conflicts. The publish starts from the base
		// and replaces the branch, leased on the tip it found
		// (ReplacesBranchRevision); the caller still holds that tip to the
		// module path, so someone else's change on it is refused, never
		// overwritten.
		replacesRevision, continues = branchRevision, false
	}
	if continues {
		if _, err = gitCommand(ctx, repo, "checkout", "--quiet", "-b", promotionBranch, remoteRef); err != nil {
			cleanup()
			return "", nil, "", "", "", err
		}
	} else {
		branchRevision = ""
		if _, err = gitCommand(ctx, repo, "checkout", "--quiet", "-b", promotionBranch, baseRef); err != nil {
			cleanup()
			return "", nil, "", "", "", err
		}
		// A local promotion with no branch yet starts from the last
		// promotion, which is the base: nothing new is then "already
		// promoted", not "no changes".
		if selfPromotes {
			branchRevision = baseRevision
		}
	}
	status, err := gitCommand(ctx, repo, "status", "--porcelain=v1")
	if err != nil {
		cleanup()
		return "", nil, "", "", "", err
	}
	if status != "" {
		cleanup()
		return "", nil, "", "", "", fmt.Errorf("publication checkout is unexpectedly dirty")
	}
	return repo, cleanup, baseRevision, branchRevision, replacesRevision, nil
}

// restoreDeliveredOverlays puts the delivery directories of a module path back
// as the base branch delivered them, after a restore put a historical revision
// of them in place: a rollback is computed against delivered history exactly
// as a forward publish is. A directory the base branch does not hold is left
// absent.
func restoreDeliveredOverlays(ctx context.Context, repo, baseBranch, targetPath string) error {
	ref := "refs/remotes/origin/" + baseBranch
	for _, directory := range []string{moduleManifestDir} {
		path := filepath.ToSlash(filepath.Join(targetPath, directory))
		// The restore left the historical overlays staged; -f drops them
		// whether staged or not.
		if _, err := gitCommand(ctx, repo, "rm", "-r", "-f", "-q", "--ignore-unmatch", "--", path); err != nil {
			return err
		}
		if _, err := gitCommand(ctx, repo, "checkout", ref, "--", path); err != nil {
			if gitSaysAbsent(err) {
				continue
			}
			return fmt.Errorf("restore the delivered %s from %s: %w", directory, baseBranch, err)
		}
	}
	return nil
}

func restoreCloneTree(ctx context.Context, repo, targetPath, revision string) error {
	if _, err := gitCommand(ctx, repo, "rm", "-r", "--ignore-unmatch", "--", targetPath); err != nil {
		return err
	}
	if _, err := gitCommand(ctx, repo, "checkout", revision, "--", targetPath); err != nil {
		return fmt.Errorf("restore GitOps tree from %s: %w", revision, err)
	}
	if _, err := confinedJoin(repo, targetPath); err != nil {
		return err
	}
	return nil
}

func replaceCloneTree(source, root, destinationPath string) error {
	destination, err := confinedJoin(root, destinationPath)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(destination); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	return copyTree(source, destination)
}

// publicationCellPaths answers, for one publication, everything the
// environment's cell file contributes to it: the file itself (nil where the
// environment is not hosted or has none), the paths a promotion of this module
// OWNS on the branch, and the paths this publication WRITES.
//
// The two path sets differ, and that difference is the point. A promotion of
// this module writes the cell file whether or not this publication carries one
// — a rollback does not — so a stale branch carrying it is the module's own
// earlier promotion and never someone else's work, and must not be refused as
// unrelated. What is WRITTEN is staged, and a pathspec matching nothing fails
// the staging of everything, so the carried file joins that list only when
// there is one to carry.
func publicationCellPaths(
	workspace *resources.Workspace,
	env *environments.Environment,
	gitopsPath, targetPath, restoreRevision string,
) (cell *publicationCell, owned, published []string, carried string, err error) {
	if cell, err = publicationCellFile(workspace, env, gitopsPath); err != nil {
		return nil, nil, nil, "", err
	}
	owned, published = []string{targetPath}, []string{targetPath}
	if env.Host != nil {
		owned = append(owned, deliveryCellPath(gitopsPath, env.Name))
	}
	if cell != nil && restoreRevision == "" {
		carried = cell.delivered
		published = append(published, carried)
	}
	return cell, owned, published, carried, nil
}

// ErrNoChanges is a publication that would change nothing on the delivery
// base: the base already carries the render.
var ErrNoChanges = errors.New("promotion has no changes")

// stagePublication stages exactly the paths this publication writes and reports
// what moved against startRevision, with the diff that is signed and reviewed.
// A publication that changes nothing is refused, unless it is continuing a
// branch that already carries the change.
func stagePublication(ctx context.Context, repo, startRevision, branchRevision string, publishedPaths []string) ([]string, string, error) {
	if _, err := gitCommand(ctx, repo, append([]string{gitAddVerb, "-A", "--"}, publishedPaths...)...); err != nil {
		return nil, "", err
	}
	changed, err := stagedPathsSince(ctx, repo, startRevision, publishedPaths...)
	if err != nil {
		return nil, "", err
	}
	if len(changed) == 0 && branchRevision == "" {
		return nil, "", ErrNoChanges
	}
	diff, err := gitCommand(ctx, repo, append([]string{"diff", "--cached", "--binary", startRevision, "--"}, publishedPaths...)...)
	if err != nil {
		return nil, "", err
	}
	return changed, diff, nil
}

func stagedPathsSince(ctx context.Context, repo, revision string, paths ...string) ([]string, error) {
	args := make([]string, 0, 6+len(paths))
	args = append(args, "diff", "--cached", "--name-only", "-z", revision, "--")
	args = append(args, paths...)
	output, err := gitCommandBytes(ctx, repo, args...)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, raw := range bytes.Split(output, []byte{0}) {
		if len(raw) > 0 {
			changed = append(changed, string(raw))
		}
	}
	sort.Strings(changed)
	return changed, nil
}

func changedPathsBetween(ctx context.Context, repo, baseRevision, branchRevision string) ([]string, error) {
	output, err := gitCommandBytes(ctx, repo, "diff", "--name-only", "-z", baseRevision+"..."+branchRevision)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, raw := range bytes.Split(output, []byte{0}) {
		if len(raw) > 0 {
			paths = append(paths, string(raw))
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// shortRevision abbreviates a commit for a message, defensively: a refusal must
// never panic on a value it is only reporting.
func shortRevision(revision string) string {
	if len(revision) <= 12 {
		return revision
	}
	return revision[:12]
}

func openOrUpdatePullRequest(ctx context.Context, prepared *preparedRepository, request *PublishRequest, commit string) (string, int, error) {
	if prepared.plan.RepositorySlug == "" {
		reviewRef := localReviewRef(prepared.plan.PromotionBranch, commit)
		refspec := commit + ":" + reviewRef
		var err error
		if prepared.plan.SelfPromotes {
			err = prepared.plan.LocalRepository.publishRef(ctx, prepared.plan.Repository, prepared.dir, commit, reviewRef)
		} else {
			_, err = gitCommand(ctx, prepared.dir, "push", "--porcelain", "--", "origin", refspec)
		}
		if err != nil {
			return "", 0, fmt.Errorf("publish local review ref: %w", err)
		}
		return prepared.plan.Repository + "#" + reviewRef, 0, nil
	}
	title := strings.TrimSpace(request.Title)
	if title == "" {
		title = fmt.Sprintf("Promote %s to %s", request.Module, request.Environment)
	}
	body := strings.TrimSpace(request.Body)
	if body == "" {
		body = fmt.Sprintf(
			"Render digest: `%s`\n\nService snapshot: `%s`\n\nSigned commit: `%s`",
			prepared.plan.RenderDigest,
			prepared.plan.SnapshotRevision,
			commit,
		)
	}
	owner, repo, err := splitRepositorySlug(prepared.plan.RepositorySlug)
	if err != nil {
		return "", 0, err
	}
	client, err := gh.NewClient()
	if err != nil {
		return "", 0, err
	}
	existing, _, err := client.PullRequests.List(ctx, owner, repo, &github.PullRequestListOptions{
		State: "open",
		Head:  owner + ":" + prepared.plan.PromotionBranch,
		Base:  prepared.plan.BaseBranch,
	})
	if err != nil {
		return "", 0, fmt.Errorf("inspect promotion pull request: %w", err)
	}
	if len(existing) > 1 {
		return "", 0, fmt.Errorf("multiple open promotion pull requests target %s", prepared.plan.PromotionBranch)
	}
	if len(existing) == 1 {
		pr := existing[0]
		if pr.GetHead().GetSHA() != commit {
			// The open pull request's head is not the commit this publish just
			// pushed — and the push WAS verified: twenty lines up,
			// publicationRemoteRef confirmed refs/heads/<promotion> resolves to
			// exactly this commit, and a promotion branch moved under us is
			// refused by the force-with-lease path with its own error.
			//
			// So this says what it can establish and no more: the two differ, and
			// re-running publish regenerates the promotion. It deliberately does
			// NOT name a cause. The earlier version blamed "another promotion
			// moved the base", which the ref check above rules out — asserting a
			// cause the control flow denies is the defect this branch exists to
			// remove, and it was committed here first.
			return "", 0, fmt.Errorf(
				"promotion pull request #%d for %s is stale: its head is %s and this publish pushed %s to that branch. Re-run publish for %s to regenerate the promotion",
				pr.GetNumber(), prepared.plan.PromotionBranch, shortRevision(pr.GetHead().GetSHA()), shortRevision(commit), prepared.plan.PromotionBranch)
		}
		if _, _, editErr := client.PullRequests.Edit(ctx, owner, repo, pr.GetNumber(), &github.PullRequest{
			Title: github.Ptr(title),
			Body:  github.Ptr(body),
		}); editErr != nil {
			return "", 0, fmt.Errorf("update promotion pull request: %w", editErr)
		}
		return pr.GetHTMLURL(), pr.GetNumber(), nil
	}
	created, _, err := client.PullRequests.Create(ctx, owner, repo, &github.NewPullRequest{
		Title: github.Ptr(title),
		Head:  github.Ptr(prepared.plan.PromotionBranch),
		Base:  github.Ptr(prepared.plan.BaseBranch),
		Body:  github.Ptr(body),
	})
	if err != nil {
		return "", 0, fmt.Errorf("open promotion pull request: %w", err)
	}
	return verifyPullRequest(ctx, client, owner, repo, created.GetNumber(), prepared.plan.BaseBranch, commit)
}

func splitRepositorySlug(slug string) (string, string, error) {
	owner, repo, ok := strings.Cut(slug, "/")
	if !ok || owner == "" || repo == "" {
		return "", "", fmt.Errorf("invalid repository %q", slug)
	}
	return owner, repo, nil
}

func localReviewRef(promotionBranch, commit string) string {
	return "refs/codefly/reviews/" + strings.ReplaceAll(promotionBranch, "/", "-") + "/" + commit
}

func verifyPullRequest(ctx context.Context, client *github.Client, owner, repo string, number int, baseBranch, commit string) (string, int, error) {
	pr, _, err := client.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return "", 0, fmt.Errorf("verify promotion pull request: %w", err)
	}
	if pr.GetHead().GetSHA() != commit || pr.GetBase().GetRef() != baseBranch {
		return "", 0, fmt.Errorf(
			"promotion pull request targets %s at %s, expected %s at %s",
			pr.GetBase().GetRef(), pr.GetHead().GetSHA(), baseBranch, commit,
		)
	}
	return pr.GetHTMLURL(), pr.GetNumber(), nil
}

func resolveGitops(workspace *resources.Workspace, environment string, local bool) (*repositoryConfig, string, string, string, error) {
	if workspace == nil {
		return nil, "", "", "", fmt.Errorf("workspace is required")
	}
	var config repositoryConfig
	declared, err := environments.FromWorkspace(workspace)
	if err != nil {
		return nil, "", "", "", err
	}
	var selected *environments.Environment
	for _, candidate := range declared {
		if candidate.Name != environment || candidate.Gitops == nil {
			continue
		}
		selected = candidate
		config = repositoryConfig{
			RepoURL:      candidate.Gitops.RepoURL,
			FetchRepoURL: candidate.Gitops.FetchRepoURL,
			Path:         candidate.Gitops.Path,
			Branch:       candidate.Gitops.Branch,
		}
		break
	}
	defaults, err := environments.WorkspaceGitops(workspace)
	if err != nil {
		return nil, "", "", "", err
	}
	if config.RepoURL == "" && defaults != nil {
		// An environment may override the path alone — in the workspace's
		// repository, on its branch.
		config = repositoryConfig{
			RepoURL:      defaults.RepoURL,
			FetchRepoURL: defaults.FetchRepoURL,
			Branch:       defaults.Branch,
		}
	}
	// The path is selected exactly as the render selected it when it laid
	// the tree out (moduleOwnedPath), so the publish delivers where the
	// render said it would.
	config.Path = gitopsPathOf(selected, defaults)
	if config.RepoURL == "" {
		return nil, "", "", "", fmt.Errorf("environment %q gitops.repo-url is required", environment)
	}
	slug, err := validateRepositoryURL(config.RepoURL, local)
	if err != nil {
		return nil, "", "", "", err
	}
	baseBranch := strings.TrimSpace(config.Branch)
	if baseBranch == "" {
		baseBranch = DefaultDeliveryBranch
	}
	pathRoot, err := validateRelativePath(config.Path)
	if err != nil {
		return nil, "", "", "", fmt.Errorf("gitops.path: %w", err)
	}
	return &config, slug, baseBranch, pathRoot, nil
}

// localFetchRemoteHost returns the container-DNS host of the managed local k3d
// fetch remote (#201) when the publication promotes locally against a portable,
// non-file repo-url. Argo then fetches from that in-cluster host while repo-url
// stays a committable github URL. It is empty for every other publication,
// leaving the publication-repo match in force.
func localFetchRemoteHost(workspace *resources.Workspace, request *PublishRequest, config *repositoryConfig) (string, error) {
	if !request.Local || strings.TrimSpace(config.FetchRepoURL) == "" {
		return "", nil
	}
	if strings.HasPrefix(strings.TrimSpace(config.RepoURL), "file://") {
		return "", nil
	}
	remote, err := NewFetchRemote(workspace, request.Environment)
	if err != nil {
		return "", fmt.Errorf("derive local fetch remote identity: %w", err)
	}
	return remote.Spec.DNSName, nil
}

func validateRepositoryURL(raw string, local bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("workspace.gitops.repo-url is required")
	}
	if match := scpGitURLPattern.FindStringSubmatch(raw); len(match) == 3 {
		return match[1] + "/" + strings.TrimSuffix(match[2], ".git"), nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("workspace.gitops.repo-url: %w", err)
	}
	if parsed.User != nil && parsed.Scheme == httpsScheme {
		return "", fmt.Errorf("workspace.gitops.repo-url must not contain credentials")
	}
	if parsed.Scheme == sshScheme && parsed.User != nil {
		if _, hasPassword := parsed.User.Password(); hasPassword {
			return "", fmt.Errorf("workspace.gitops.repo-url must not contain credentials")
		}
	}
	if strings.Contains(parsed.Hostname(), "*") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("workspace.gitops.repo-url contains unsafe authority")
	}
	switch parsed.Scheme {
	case httpsScheme, sshScheme:
		if parsed.Hostname() != "github.com" {
			return "", fmt.Errorf("GitHub repository host must be github.com")
		}
		if parsed.Scheme == sshScheme && parsed.User != nil && parsed.User.Username() != "git" {
			return "", fmt.Errorf("GitHub SSH repository user must be git")
		}
		parts := strings.Split(strings.Trim(strings.TrimSuffix(parsed.Path, ".git"), "/"), "/")
		if len(parts) != 2 || !githubSegmentPattern.MatchString(parts[0]) || !githubSegmentPattern.MatchString(parts[1]) {
			return "", fmt.Errorf("workspace.gitops.repo-url must identify owner/repository")
		}
		return parts[0] + "/" + parts[1], nil
	case "file":
		if !local {
			return "", fmt.Errorf("file GitOps repositories are allowed only for local qualification")
		}
		if parsed.User != nil || parsed.Host != "" || !filepath.IsAbs(parsed.Path) {
			return "", fmt.Errorf("local GitOps repository must be an absolute file URL without credentials")
		}
		return "", nil
	default:
		return "", fmt.Errorf("workspace.gitops.repo-url must use HTTPS or SSH")
	}
}

func validateRelativePath(value string) (string, error) {
	if value == "" || value == "." {
		return "", nil
	}
	if strings.Contains(value, `\`) || strings.ContainsAny(value, "\x00\r\n") {
		return "", fmt.Errorf("%q contains unsafe path characters", value)
	}
	clean := filepath.Clean(filepath.FromSlash(value))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q escapes the repository", value)
	}
	return filepath.ToSlash(clean), nil
}

func confinedJoin(root, relative string) (string, error) {
	target := filepath.Join(root, filepath.FromSlash(relative))
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("GitOps destination %q escapes repository", relative)
	}
	current := root
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		if component == "." || component == "" {
			continue
		}
		current = filepath.Join(current, component)
		info, statErr := os.Lstat(current)
		if os.IsNotExist(statErr) {
			break
		}
		if statErr != nil {
			return "", fmt.Errorf("inspect GitOps destination %q: %w", relative, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("GitOps destination %q traverses symbolic link %s", relative, current)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("GitOps destination %q traverses non-directory %s", relative, current)
		}
	}
	return target, nil
}

func publishPlanID(plan *PublishPlan, restoreRevision string) (string, error) {
	planCopy := *plan
	planCopy.ID = ""
	planCopy.Diff = ""
	// The carriers are the plan's output, carried to the publish that
	// executes it; the plan is identified by what they sign, not by them.
	planCopy.Carriers = nil
	payload := struct {
		Plan            PublishPlan `json:"plan"`
		DiffSHA256      string      `json:"diffSha256"`
		RestoreRevision string      `json:"restoreRevision,omitempty"`
	}{
		Plan: planCopy, DiffSHA256: hashString(plan.Diff), RestoreRevision: restoreRevision,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode publication plan: %w", err)
	}
	return hashBytes(data), nil
}

func sanitizeRef(value string) string {
	var result strings.Builder
	for _, r := range strings.ToLower(value) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			result.WriteRune(r)
		} else {
			result.WriteByte('-')
		}
	}
	return strings.Trim(result.String(), "-")
}

func hashString(value string) string {
	return hashBytes([]byte(value))
}

func hashBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func writeReceipt(root, kind, name string, value any) error {
	if filepath.Base(kind) != kind || filepath.Base(name) != name || kind == "." || name == "." {
		return fmt.Errorf("invalid GitOps receipt path")
	}
	dir := filepath.Join(root, ".codefly", "gitops", kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create GitOps receipt directory: %w", err)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode GitOps receipt: %w", err)
	}
	data = append(data, '\n')
	temp, err := os.CreateTemp(dir, ".receipt-")
	if err != nil {
		return fmt.Errorf("create GitOps receipt: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, filepath.Join(dir, name)); err != nil {
		return fmt.Errorf("install GitOps receipt: %w", err)
	}
	return nil
}

func validatePathComponent(label, value string) error {
	if len(value) > 253 || !pathComponentPattern.MatchString(value) || filepath.Base(value) != value {
		return fmt.Errorf("%s %q is not a safe path component", label, value)
	}
	return nil
}

func LoadPublishResult(root, module, environment string) (PublishResult, error) {
	if err := validatePathComponent("module", module); err != nil {
		return PublishResult{}, err
	}
	if err := validatePathComponent("environment", environment); err != nil {
		return PublishResult{}, err
	}
	path := filepath.Join(root, ".codefly", "gitops", "publications", module+"-"+environment+jsonExtension)
	data, err := os.ReadFile(path)
	if err != nil {
		return PublishResult{}, fmt.Errorf("read publication receipt: %w", err)
	}
	var result PublishResult
	if err := json.Unmarshal(data, &result); err != nil {
		return PublishResult{}, fmt.Errorf("decode publication receipt: %w", err)
	}
	if result.SnapshotRevision == "" || result.Commit == "" || result.Tree == "" || result.RenderDigest == "" || !result.Signed {
		return PublishResult{}, fmt.Errorf("publication receipt is incomplete")
	}
	return result, nil
}

// gitSigningConfigured reports whether the shell's git has a signing identity
// for commits: commit.gpgsign asks for one on every commit, and a
// user.signingkey names one even where gpgsign is off. Either answers git's
// own configuration, including the GIT_CONFIG_* environment, so an operator
// expresses the choice where git reads it rather than through a flag here.
func gitSigningConfigured(ctx context.Context, dir string) (bool, error) {
	gpgsign, err := gitCommand(ctx, dir, "config", "--type=bool", "--default", "false", "commit.gpgsign")
	if err != nil {
		return false, fmt.Errorf("read git signing configuration: %w", err)
	}
	if gpgsign == "true" {
		return true, nil
	}
	key, err := gitCommand(ctx, dir, "config", "--default", "", "user.signingkey")
	if err != nil {
		return false, fmt.Errorf("read git signing configuration: %w", err)
	}
	return key != "", nil
}

const gitAddVerb = "add"

func gitCommand(ctx context.Context, dir string, args ...string) (string, error) {
	return command(ctx, dir, "git", args...)
}

func gitCommandWithEnv(ctx context.Context, dir string, environment []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), environment...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), message)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func gitCommandBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), message)
	}
	return stdout.Bytes(), nil
}

func command(ctx context.Context, dir, name string, args ...string) (string, error) {
	return commandWithEnvironment(ctx, dir, nil, name, args...)
}

func commandWithEnvironment(
	ctx context.Context,
	dir string,
	environment []string,
	name string,
	args ...string,
) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = environment
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), message)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// deliveryPublication is what settling the delivery documents at publish needs
// beyond the staged tree: the base branch they are settled against, the signer
// and target, and the cell file to carry into the repository.
type deliveryPublication struct {
	localRepository *LocalRepositoryIdentity
	repositoryURL   string
	baseBranch      string
	options         deliveryPublishOptions
	// workspace and env are the services the tree's units render, and the
	// host block, which the delivery documents are settled against.
	workspace *resources.Workspace
	env       *environments.Environment
	// local selects qualification; supplied records explicit custody.
	local    bool
	supplied bool
}

// stageAndSettleDelivery copies the render's delivery documents into the
// staged tree and settles them against the base branch.
func stageAndSettleDelivery(
	ctx context.Context,
	repo, target, targetPath, rendered string,
	inventory *Inventory,
	environment string,
	publication *deliveryPublication,
) (*InventoryDelivery, error) {
	if publication == nil {
		return nil, nil
	}
	// Only this environment's overlay is staged, into a delivery directory
	// that keeps every other environment's as delivered: a publish never
	// removes a document it did not author under its own environment, so a
	// path another environment delivered to — one no longer in the
	// configuration included — keeps its generations and its tombstones. A
	// render that declares none here clears its own overlay for the
	// tombstones the settlement writes from the base branch's record.
	for _, directory := range []string{moduleManifestDir} {
		overlay := filepath.ToSlash(filepath.Join(directory, "overlays", environment))
		source := filepath.Join(rendered, filepath.FromSlash(overlay))
		switch _, err := os.Stat(source); {
		case err == nil:
			if err = replaceCloneTree(source, repo, filepath.ToSlash(filepath.Join(targetPath, overlay))); err != nil {
				return nil, fmt.Errorf("stage rendered delivery documents: %w", err)
			}
		case errors.Is(err, fs.ErrNotExist):
			if err = os.RemoveAll(filepath.Join(target, filepath.FromSlash(overlay))); err != nil {
				return nil, fmt.Errorf("clear the delivery overlay the render no longer declares: %w", err)
			}
		default:
			return nil, fmt.Errorf("read the rendered delivery overlay: %w", err)
		}
	}
	if err := publication.declareEnvelope(inventory, environment); err != nil {
		return nil, err
	}
	if err := publication.listPreparedBindings(ctx, environment); err != nil {
		return nil, err
	}
	return settleManifestDelivery(ctx, repo, publication.baseBranch, target, targetPath, environment, inventory, &publication.options)
}

// gitSaysAbsent reports a git read that failed because the path or the ref
// does not exist, as opposed to a repository that could not be read at all.
func gitSaysAbsent(err error) bool {
	message := err.Error()
	for _, absent := range []string{"does not exist in", "exists on disk, but not in", "Not a valid object name", "invalid object name", "did not match any file(s) known to git"} {
		if strings.Contains(message, absent) {
			return true
		}
	}
	return false
}
