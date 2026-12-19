package gitops

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/core/resources"
)

// prepareSinglePR stages an already rendered composition in a private checkout.
// Unlike sequential publication, no snapshot ref moves until the complete plan
// (including every carrier and the one CellFile) has been reproduced and approved.
func prepareSinglePR(ctx context.Context, workspace *resources.Workspace, request *PublishRequest, restore string) (*preparedRepository, error) {
	if request.Local || restore != "" || request.RefreshTelemetry || request.AllowUnresolvedContracts || len(request.Advance) > 0 || len(request.AllowCellRemovals) > 0 || request.PromotionBranch == "" {
		return nil, fmt.Errorf("single-PR publication requires an explicit review branch and a complete hosted render without overrides or withdrawals")
	}
	env, err := orchestration.SelectEnvironment(workspace, request.Environment)
	if err != nil {
		return nil, err
	}
	if env.Host == nil {
		return nil, fmt.Errorf("a single promotion requires a host")
	}
	host, _, _ := env.Host.DeliveryEndpoint()
	if host != request.Module {
		return nil, fmt.Errorf("a single promotion must be anchored at the delivery host")
	}
	config, slug, branch, root, err := resolveGitops(workspace, request.Environment, false)
	if err != nil {
		return nil, err
	}
	if request.PromotionBranch == branch {
		return nil, fmt.Errorf("promotion branch must differ from delivery branch")
	}
	if err = refuseSharedDeliveryPath(workspace, request.Environment, false); err != nil {
		return nil, err
	}
	cell, err := publicationCellFile(workspace, env, root)
	if err != nil {
		return nil, err
	}
	modules, err := workspace.LoadModules(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range modules {
		if !env.WithdrawsModule(m) {
			names = append(names, m.Name)
		}
	}
	if err = checkReviewMembership(names, cell, request.Module, branch, request.PromotionBranch, env.Name); err != nil {
		return nil, err
	}
	order, err := PublishOrder(ctx, workspace, env, names)
	if err != nil {
		return nil, err
	}
	repo, cleanup, base, head, replaces, err := clonePromotionRepository(ctx, config.RepoURL, branch, request.PromotionBranch, false, nil)
	if err != nil {
		return nil, err
	}
	prepared := &preparedRepository{dir: repo, cleanup: cleanup, plan: PublishPlan{
		Repository: config.RepoURL, RepositorySlug: slug, Path: root, BaseBranch: branch, BaseRevision: base,
		PromotionBranch: request.PromotionBranch, BranchRevision: head, ExistingCommit: head, ReplacesBranchRevision: replaces,
		Environment: env.Name, Module: request.Module, CellFile: cell.delivered, Carriers: map[string][]byte{},
	}}
	if err = prepared.stageComposition(ctx, workspace, env, request, config, cell, order); err != nil {
		cleanup()
		return nil, err
	}
	return prepared, nil
}

func checkReviewMembership(names []string, cell *publicationCell, host, base, branch, environment string) error {
	if cell == nil || len(names) < 2 || !slices.Contains(names, host) {
		return fmt.Errorf("single-PR publication requires a rendered CellFile with the host and its composed modules")
	}
	var rendered []string
	for _, ns := range cell.file.Namespaces {
		rendered = append(rendered, ns.Module)
	}
	slices.Sort(rendered)
	slices.Sort(names)
	if !slices.Equal(rendered, names) {
		return fmt.Errorf("CellFile membership differs from the active composition")
	}
	seen := map[string]bool{branch: true, base: true}
	for _, name := range names {
		if err := validatePathComponent("module", name); err != nil {
			return err
		}
		snapshot := serviceSnapshotBranch(name, environment)
		if seen[snapshot] {
			return fmt.Errorf("snapshot branch collision for %s", name)
		}
		seen[snapshot] = true
	}
	return nil
}

// Carrier keys are local to a module. Preserve that scope across planning
// and execution even when two modules use the same document identifier.
func memberRequest(request *PublishRequest, name string) PublishRequest {
	member := *request
	member.Module = name
	member.SinglePR = false
	if request.Carriers != nil {
		member.Carriers = make(map[string][]byte)
		for key, value := range request.Carriers {
			if k, ok := strings.CutPrefix(key, name+"/"); ok {
				member.Carriers[k] = value
			}
		}
	}
	return member
}

func (p *preparedRepository) stageComposition(ctx context.Context, workspace *resources.Workspace, env *environments.Environment, request *PublishRequest, config *repositoryConfig, cell *publicationCell, names []string) error {
	plan := &p.plan
	paths := make([]string, 1, 1+len(names))
	paths[0] = cell.delivered
	for _, name := range names {
		paths = append(paths, deliveryModulePath(plan.Path, name))
	}
	if err := refuseUnrelatedPromotionChanges(ctx, p.dir, plan.BaseRevision, plan.PromotionBranch, paths, nil, plan.BranchRevision, plan.ReplacesBranchRevision); err != nil {
		return err
	}
	inventories := map[string]*Inventory{}
	for _, name := range names {
		member := memberRequest(request, name)
		if err := rejectUnboundPublication(ctx, workspace, name); err != nil {
			return err
		}
		rendered := moduleRenderDestination(workspace, env.Name, name)
		inventory, err := loadRenderedPublication(ctx, workspace, &member, env, rendered, plan.Path)
		if err != nil {
			return fmt.Errorf("module %s: %w", name, err)
		}
		pub, err := newDeliveryPublication(&member, plan.BaseBranch)
		if err != nil {
			return err
		}
		if err = pub.addressHost(ctx, workspace, env); err != nil {
			return err
		}
		base := &compositionBase{repo: p.dir, gitopsPath: plan.Path, branch: plan.BaseBranch, revision: plan.BaseRevision, module: name, hostsDelivery: inventory.HostsDelivery}
		previous, claim, removals, err := judgeCompositionRemovals(ctx, workspace, env, cell, base)
		if err != nil {
			return err
		}
		if removals.any() {
			return fmt.Errorf("review withdrawals separately before a single-PR release")
		}
		_, removed, err := holdCellToBase(cell, env, plan.BaseBranch, previous, nil, claim)
		if err != nil {
			return err
		}
		if len(removed) > 0 {
			return fmt.Errorf("review CellFile removals separately before a single-PR release")
		}
		targetPath := deliveryModulePath(plan.Path, name)
		target, err := confinedJoin(p.dir, targetPath)
		if err != nil {
			return err
		}
		clone := &publicationClone{repo: p.dir, target: target, targetPath: targetPath, config: config, publication: pub}
		revision, settled, err := stagePublicationTree(ctx, workspace, &member, env, clone, rendered, &inventory, "")
		if err != nil {
			return fmt.Errorf("stage %s: %w", name, err)
		}
		if err = holdTreeToCell(ctx, env, rendered, &settled, cell, base); err != nil {
			return err
		}
		stale, err := holdBaseConsumers(ctx, workspace, env, &member, p.dir, plan.BaseBranch, plan.Path, "", &settled)
		if err != nil {
			return err
		}
		plan.StaleConsumers = append(plan.StaleConsumers, stale...)
		inventories[name] = &settled
		plan.Members = append(plan.Members, PromotionMember{Module: name, RenderDigest: settled.Digest, SnapshotRevision: revision, Delivery: settled.Delivery})
		if name == request.Module {
			plan.Delivery, plan.SnapshotRevision, plan.RenderDigest = settled.Delivery, revision, settled.Digest
		}
		for key, value := range pub.options.Carriers {
			plan.Carriers[name+"/"+key] = value
		}
	}
	// A provider being proposed with its consumer must be judged at the
	// proposed bytes. A missing provider cannot fall back to a retired tree.
	resolve := func(name string) (*Inventory, error) {
		if inv, ok := inventories[name]; ok {
			return inv, nil
		}
		return nil, fmt.Errorf("module %s is absent from this promotion", name)
	}
	for _, name := range names {
		plan.ContractChecks = append(plan.ContractChecks, checkContracts(inventories[name], resolve, false)...)
	}
	if violation := firstContractViolation(plan.ContractChecks); violation != "" {
		return fmt.Errorf("gitops publish blocked by contract admission: %s", violation)
	}
	if err := carryCell(cell, cell.delivered, p.dir); err != nil {
		return err
	}
	var err error
	plan.Changed, plan.Diff, err = stagePublication(ctx, p.dir, firstNonEmpty(plan.BranchRevision, plan.BaseRevision), plan.BranchRevision, paths)
	if err != nil {
		return err
	}
	plan.ID, err = publishPlanID(plan, "")
	return err
}

func checkPromotionBase(ctx context.Context, p *preparedRepository) error {
	ref := "refs/heads/" + p.plan.BaseBranch
	answer, err := publicationRemoteRef(ctx, p, ref)
	if err != nil {
		return err
	}
	fields := strings.Fields(answer)
	if len(fields) != 2 || fields[1] != ref || fields[0] != p.plan.BaseRevision {
		return fmt.Errorf("delivery base changed after review; plan again")
	}
	return nil
}

// advertiseSnapshots verifies every immutable revision before the review
// branch can move. Some servers exclude hidden refs from the transaction
// even with --atomic. A partial advertisement must never update an open PR.
func advertiseSnapshots(ctx context.Context, p *preparedRepository) error {
	if err := checkPromotionBase(ctx, p); err != nil {
		return err
	}
	if len(p.plan.Changed) != 0 {
		args := []string{"push", "--porcelain", "--atomic", "--", "origin"}
		for _, member := range p.plan.Members {
			ref := serviceSnapshotBranch(member.Module, p.plan.Environment)
			args = append(args, member.SnapshotRevision+":refs/heads/"+ref)
		}
		if _, err := gitCommand(ctx, p.dir, args...); err != nil {
			return fmt.Errorf("publish composition snapshots before review: %w", err)
		}
	}
	for _, member := range p.plan.Members {
		snapshot := serviceSnapshotBranch(member.Module, p.plan.Environment)
		if err := verifyServiceSnapshotRef(ctx, p.dir, snapshot, member.SnapshotRevision); err != nil {
			return fmt.Errorf("module %s: %w", member.Module, err)
		}
	}
	return checkPromotionBase(ctx, p)
}
