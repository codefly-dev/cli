package ci

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/codefly-dev/core/resources"
)

func TestShardsDistributeWholeTasksByWeight(t *testing.T) {
	tasks := make([]ReplayTask, 5)
	for i, name := range []string{"a", "b", "c", "d", "e"} {
		tasks[i] = ReplayTask{Phase: ciPhaseTest, Service: PlannedService{Service: name}}
	}
	for _, tc := range []struct {
		weights map[string]int64
		want    []int
	}{
		{nil, []int{0, 1, 0, 1, 0}},
		{map[string]int64{"a": 40, "c": 400, "unselected": 42}, []int{1, 1, 0, 1, 1}},
	} {
		got, err := assignTestShards(tasks, tc.weights, 2)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("assignment %v, %v, want %v", got, err, tc.want)
		}
	}
}

func TestShardAdmission(t *testing.T) {
	oldIndex, oldFlags, oldTemporary, oldReuse := runShardIndex, runShard, temporaryPorts, ciReuse.enabled
	oldDisposable, oldServiceOverrides, oldPorts := disposableRuntime, runAllowServiceOverrides, portOverrideFlags
	t.Cleanup(func() {
		runShardIndex, runShard, temporaryPorts, ciReuse.enabled = oldIndex, oldFlags, oldTemporary, oldReuse
		disposableRuntime, runAllowServiceOverrides, portOverrideFlags = oldDisposable, oldServiceOverrides, oldPorts
	})
	for _, tc := range []struct {
		name   string
		mutate func(p *Plan)
		want   string
	}{
		{"without plan", func(p *Plan) { p.replay = nil }, "validated --plan"},
		{"mixed phases", func(p *Plan) { p.replay.Invocation.Phases = []string{"test", "lint"} }, "--phase test alone"},
		{"no run ID", func(*Plan) { runShard.run = "/" }, "--shard-run"},
		{"no isolation", func(*Plan) { temporaryPorts = false }, "--temporary-ports"},
		{"disposable", func(*Plan) { disposableRuntime = true }, "--disposable"},
		{"service overrides", func(*Plan) { runAllowServiceOverrides = true }, "service overrides"},
		{"port overrides", func(*Plan) { portOverrideFlags = []string{"override"} }, "port overrides"},
		{"reuse", func(*Plan) { ciReuse.enabled = true }, "result reuse"},
		{"zero", func(*Plan) { runShardIndex = "0/2" }, "one-based"},
		{"out of bounds", func(*Plan) { runShardIndex = "3/2" }, "one-based"},
		{"invalid", func(*Plan) { runShardIndex = "1/2/3" }, "one-based"},
		{"single", func(*Plan) { runShardIndex = "1/1" }, "2 to 1024"},
		{"invalid weight", func(*Plan) { runShard.weights = []string{"a=0"} }, "--shard-weight"},
		{"duplicate weight", func(*Plan) { runShard.weights = []string{"a=1", "a=2"} }, "duplicate --shard-weight"},
		{"dependency", func(p *Plan) { p.replay.Tasks[0].Prerequisites = []string{"other"} }, "dependent test task"},
		{"duplicate task", func(p *Plan) { p.replay.Tasks = append(p.replay.Tasks, p.replay.Tasks[0]) }, "duplicated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := &Plan{replay: &ReplayPlan{
				Selection:  &Plan{workspaceServices: []string{"a"}},
				Invocation: ReplayInvocation{Phases: []string{ciPhaseTest}},
				Tasks:      []ReplayTask{{Phase: ciPhaseTest}},
			}}
			runShardIndex, runShard, temporaryPorts, ciReuse.enabled = "1/2", shardFlags{run: "run/1"}, true, false
			disposableRuntime, runAllowServiceOverrides, portOverrideFlags = false, false, nil
			tc.mutate(plan)
			if err := configureTestShard(plan, true); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func TestShardedReplayCoverage(t *testing.T) {
	root, workspace := loadSchedulerFixture(t)
	runCacheTestGit(t, root, "init")
	runCacheTestGit(t, root, "add", ".")
	runCacheTestGit(t, root, "-c", "user.name=CI Test", "-c", "user.email=ci@example.com", "commit", "-m", "fixture")
	ctx := context.Background()
	invocation := ReplayInvocation{Phases: []string{ciPhaseTest}}
	options := &PlanOptions{ChangedFiles: []string{"modules/management/services/organization/code/deleted.go"}}
	selection, err := BuildPlan(ctx, workspace, options)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := buildReplayPlan(ctx, workspace, selection, invocation)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	planPath := filepath.Join(dir, "plan.json")
	writeShardJSON(t, planPath, replay)
	plan, err := readReplayPlan(ctx, workspace, planPath, options, invocation)
	if err != nil {
		t.Fatal(err)
	}
	flags := shardFlags{run: "12345", timeout: "45m", weights: []string{"management/organization=1000"}}
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	paths := []string{filepath.Join(dir, "one.json"), filepath.Join(dir, "two.json")}
	reports := exerciseTestShards(t, workspace, plan, flags)
	if len(reports[0].Tasks) != 1 || len(reports[1].Tasks) < 2 {
		t.Fatalf("unexpected partition %v %v", reports[0].Summary, reports[1].Summary)
	}
	verify := func(t *testing.T, reports []Report, mutate func(*verifyShardOptions), want string) {
		t.Helper()
		verifier := verifyShardOptions{flags: flags}
		for i := range reports {
			verifier.digests = append(verifier.digests, writeShardJSON(t, paths[i], &reports[i]))
		}
		if mutate != nil {
			mutate(&verifier)
		}
		err := verifier.verifyReports(plan, "test-version", paths)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("got %v, want %q", err, want)
		}
	}
	verify(t, reports, nil, "")
	t.Run("retry within the same run", func(t *testing.T) {
		t.Setenv("GITHUB_RUN_ATTEMPT", "2")
		retry := exerciseTestShards(t, workspace, plan, flags)
		verify(t, []Report{reports[0], retry[1]}, nil, "")
		// A name-based download can return the failed attempt's artifact
		// even though the trusted job output contains the retry's digest.
		stale := cloneCIReport(&reports[1])
		stale.Status = reportStatusFailed
		verify(t, []Report{reports[0], retry[1]}, func(_ *verifyShardOptions) {
			writeShardJSON(t, paths[1], &stale)
		}, "SHA-256 mismatch")
		retry[1].Shard.Run = "67890"
		verify(t, []Report{reports[0], retry[1]}, nil, "identity")
	})
	for _, tc := range []struct {
		name   string
		mutate func(*Report)
		want   string
	}{
		{"missing", func(r *Report) { r.Tasks = r.Tasks[1:] }, "executed tasks"},
		{"duplicate", func(r *Report) { r.Tasks[0] = r.Tasks[1] }, "expected test task"},
		{"wrong lane", func(r *Report) { r.Tasks[0] = reports[0].Tasks[0] }, "expected test task"},
		{"wrong suite", func(r *Report) { r.Tasks[0].Suite = "custom" }, "expected test task"},
		{"changed runtime", func(r *Report) { r.Tasks[0].RuntimeResources = nil }, "runtime closure"},
		{"changed selection", func(r *Report) { r.Plan.Services = nil }, "selection differs"},
		{"changed revision", func(r *Report) { r.Shard.PlanDigest = "stale" }, "identity"},
		{"wrong version", func(r *Report) { r.CodeflyVersion = "older" }, "identity"},
		{"duplicate shard", func(r *Report) { r.Shard.Index = 1 }, "identity"},
		{"failed", func(r *Report) { r.Tasks[0].Status = reportStatusFailed }, "freshly executed"},
		{"cancelled", func(r *Report) { r.Tasks[0].Status = reportStatusCancelled }, "freshly executed"},
		{"skipped", func(r *Report) { r.Tasks[0].Status = reportStatusSkipped }, "freshly executed"},
		{"reused", func(r *Report) { r.Tasks[0].Status = reportStatusReused }, "freshly executed"},
		{"reused cache", func(r *Report) { r.Tasks[0].Cache.Status = cacheStatusHit }, "freshly executed"},
		{"wrong summary", func(r *Report) { r.Summary.Skipped++ }, "executed tasks"},
		{"failed run", func(r *Report) { r.Status = reportStatusFailed }, "successful partial"},
		{"full", func(r *Report) { r.Shard = nil }, "identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := cloneCIReport(&reports[1])
			tc.mutate(&changed)
			verify(t, []Report{reports[0], changed}, nil, tc.want)
		})
	}
	verify(t, reports, func(v *verifyShardOptions) { v.digests = nil }, "one trusted")
	verify(t, reports, func(v *verifyShardOptions) { v.digests[1] = v.digests[0] }, "SHA-256 mismatch")
	verify(t, reports, func(v *verifyShardOptions) { v.flags.run = "67890" }, "identity")
	verify(t, reports, func(v *verifyShardOptions) { v.flags.weights = nil }, "identity")
	verify(t, reports, func(v *verifyShardOptions) { v.flags.timeout = "30m" }, "--test-timeout")
	verify(t, reports, func(v *verifyShardOptions) { v.flags.timeout = "" }, "--test-timeout")
	verify(t, reports, func(v *verifyShardOptions) { v.flags.timeout = "0s" }, "must be positive")
	verify(t, reports, func(v *verifyShardOptions) { v.flags.timeout = "2700s" }, "")
	writeCacheTestFile(t, filepath.Join(root, "new-file"), "changed after test")
	if _, err = readReplayPlan(ctx, workspace, planPath, options, invocation); err == nil || !strings.Contains(err.Error(), "local source contents changed") {
		t.Fatalf("expected stale inputs, got %v", err)
	}
}

func exerciseTestShards(t *testing.T, workspace *resources.Workspace, plan *Plan, flags shardFlags) []Report {
	t.Helper()
	ctx := context.Background()
	reports := make([]Report, 2)
	executed := map[string]bool{}
	for i := range reports {
		lane := *plan
		if err := selectTestShard(&lane, flags, i+1, len(reports)); err != nil {
			t.Fatal(err)
		}
		reporter := fixedCIReporter(t, &lane)
		options := ScheduleOptions{Jobs: 1, FailFast: true, Phase: ciPhaseTest, Reporter: reporter, LockDependencyClosure: true}
		if err := prepareCIReportTasks(ctx, workspace, &lane, options); err != nil {
			t.Fatal(err)
		}
		action := func(_ context.Context, _ *resources.Workspace, _ *resources.Module, service *resources.Service) error {
			name := resources.WithUnique(service).Unique()
			if executed[name] {
				t.Errorf("duplicate execution %s", name)
			}
			executed[name] = true
			return nil
		}
		if err := WithPlanOptions(ctx, workspace, &lane, action, options); err != nil {
			t.Fatal(err)
		}
		reports[i] = reporter.Finalize(nil)
		if reports[i].Status != reportStatusPartial {
			t.Fatalf("shard status %s", reports[i].Status)
		}
	}
	if len(executed) != len(plan.replay.Tasks) {
		t.Fatalf("executed %v, want all %d tasks", executed, len(plan.replay.Tasks))
	}
	return reports
}

func writeShardJSON(t *testing.T, path string, value any) string {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	return artifactDigest(payload)
}

func TestShardVerifierReplaysEmptyAndSingletonSelections(t *testing.T) {
	for _, tc := range []struct {
		path  string
		count int
	}{
		{"docs/ci.md", 0},
		{"modules/management/services/worker/code/new.go", 1},
	} {
		t.Run(tc.path, func(t *testing.T) {
			root, workspace := loadSchedulerFixture(t)
			runCacheTestGit(t, root, "init")
			runCacheTestGit(t, root, "add", ".")
			runCacheTestGit(t, root, "-c", "user.name=CI Test", "-c", "user.email=ci@example.com", "commit", "-m", "fixture")
			ctx := context.Background()
			plan, err := BuildPlan(ctx, workspace, &PlanOptions{ChangedFiles: []string{tc.path}})
			if err != nil {
				t.Fatal(err)
			}
			plan.replay, err = buildReplayPlan(ctx, workspace, plan, ReplayInvocation{Phases: []string{ciPhaseTest}})
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.replay.Tasks) != tc.count {
				t.Fatalf("selected %v", plan.replay.Tasks)
			}
			dir := t.TempDir()
			planPath := filepath.Join(dir, "plan.json")
			writeShardJSON(t, planPath, plan.replay)
			// A shared weight table can include services outside this selection.
			flags := shardFlags{run: "12345", weights: []string{"management/organization=100"}}
			typo := flags
			typo.weights = []string{"management/organizaton=100"}
			lane := *plan
			if err := selectTestShard(&lane, typo, 1, 2); err == nil || !strings.Contains(err.Error(), "management/organizaton") {
				t.Errorf("runner did not identify unknown service: %v", err)
			}
			if tc.count == 1 {
				flags.timeout = "45m"
			}
			reports := exerciseTestShards(t, workspace, plan, flags)
			version, err := cli.GetCurrentVersion()
			if err != nil {
				t.Fatal(err)
			}
			t.Chdir(root)
			t.Setenv("CODEFLY_CI_BASE", "")
			t.Setenv("CODEFLY_CI_HEAD", "")
			args := []string{"--plan", planPath, "--changed-file", tc.path, "--shard-run", flags.run, "--shard-weight", flags.weights[0]}
			if flags.timeout != "" {
				args = append(args, "--test-timeout", flags.timeout)
			}
			paths := []string{filepath.Join(dir, "one.json"), filepath.Join(dir, "two.json")}
			for i := range reports {
				reports[i].CodeflyVersion = version
				args = append(args, "--report-sha256", writeShardJSON(t, paths[i], &reports[i]))
			}
			command := newVerifyShardsCmd()
			command.SetArgs(append(args, paths...))
			if err = command.Execute(); err != nil {
				t.Fatal(err)
			}
			command = newVerifyShardsCmd()
			command.SetArgs(append(append(slices.Clone(args), "--shard-weight", typo.weights[0]), paths...))
			if err = command.Execute(); err == nil || !strings.Contains(err.Error(), "management/organizaton") {
				t.Errorf("verifier did not identify unknown service: %v", err)
			}
			command = newVerifyShardsCmd()
			command.SetArgs(append(args, paths[0]))
			if err = command.Execute(); err == nil || !strings.Contains(err.Error(), "at least 2 arg") {
				t.Fatalf("expected missing empty shard to fail, got %v", err)
			}
		})
	}
}

func TestShardTimeoutBindsPartition(t *testing.T) {
	oldTimeout, oldIndex, oldFlags, oldTemporary := ciTestTimeout, runShardIndex, runShard, temporaryPorts
	t.Cleanup(func() {
		ciTestTimeout, runShardIndex, runShard, temporaryPorts = oldTimeout, oldIndex, oldFlags, oldTemporary
	})
	digest := func(timeout string) string {
		t.Helper()
		ciTestTimeout, runShardIndex, runShard, temporaryPorts = timeout, "1/2", shardFlags{run: "run/1"}, true
		p := &Plan{replay: &ReplayPlan{Invocation: ReplayInvocation{Phases: []string{ciPhaseTest}}}}
		if err := configureTestShard(p, true); err != nil {
			t.Fatal(err)
		}
		return p.shard.PlanDigest
	}
	want := digest("45m")
	if want == digest("") || want == digest("30m") {
		t.Fatal("a different test timeout yielded the same shard digest")
	}
	if want != digest("2700s") {
		t.Fatal("equivalent test budgets gave different shard digests")
	}
}
