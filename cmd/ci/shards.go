package ci

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// TestShard identifies a partial result. PlanDigest binds the complete validated
// replay, including candidate, content, invocation, task ownership, weights and test budget.
type TestShard struct {
	Index      int    `json:"index"`
	Count      int    `json:"count"`
	Run        string `json:"run"`
	PlanDigest string `json:"plan_digest"`
}

type shardFlags struct {
	run     string
	weights []string
	timeout string
}

func (flags *shardFlags) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&flags.run, "shard-run", "", "Unique workflow run ID shared by all shards and the verifier, stable across retries (GitHub Actions: GITHUB_RUN_ID)")
	cmd.Flags().StringArrayVar(&flags.weights, "shard-weight", nil, "Scheduling weight for a known workspace service, module/service=positive-integer (repeatable, default 1 per service)")
}

var (
	runShard      shardFlags
	runShardIndex string
)

func bindShardFlags() {
	runShard.bind(RunCmd)
	RunCmd.Flags().StringVar(&runShardIndex, "test-shard", "", "Run one partial test replay on an isolated runner (1/N through N/N). Requires --plan, --phase test, --temporary-ports, --shard-run and ci verify-shards")
}

func configureTestShard(plan *Plan, requested bool) error {
	if !requested {
		if len(runShard.weights) > 0 || runShard.run != "" {
			return fmt.Errorf("--shard-weight and --shard-run require --test-shard")
		}
		return nil
	}
	if disposableRuntime {
		return fmt.Errorf("--test-shard does not support --disposable image and teardown semantics")
	}
	if !temporaryPorts || len(portOverrideFlags) > 0 || ciReuse.enabled || runAllowServiceOverrides {
		return fmt.Errorf("--test-shard requires --temporary-ports and forbids port overrides, result reuse and local service overrides")
	}
	left, right, _ := strings.Cut(runShardIndex, "/")
	index, indexErr := strconv.Atoi(left)
	count, countErr := strconv.Atoi(right)
	if indexErr != nil || countErr != nil || index < 1 || index > count {
		return fmt.Errorf("--test-shard requires a one-based index/count")
	}
	flags := runShard
	flags.timeout = ciTestTimeout
	return selectTestShard(plan, flags, index, count)
}

func selectTestShard(plan *Plan, flags shardFlags, index, count int) error {
	shards, err := partitionTestReplay(plan.replay, flags, count)
	if err != nil {
		return err
	}
	// Keep the complete validated selection for agent and configuration checks.
	// Both report registration and execution read this same per-runner task list.
	replay := *plan.replay
	replay.Tasks = shards.tasks[index-1]
	plan.replay = &replay
	plan.shard = &TestShard{Index: index, Count: count, Run: flags.run, PlanDigest: shards.digest}
	return nil
}

type testPartition struct {
	digest string
	tasks  [][]ReplayTask
}

func parseShardWeights(values []string, selection *Plan) (map[string]int64, error) {
	weights := map[string]int64{}
	for _, value := range values {
		service, raw, _ := strings.Cut(value, "=")
		weight, err := strconv.ParseInt(raw, 10, 32)
		if strings.TrimSpace(service) == "" || err != nil || weight <= 0 || weights[service] != 0 {
			return nil, fmt.Errorf("invalid or duplicate --shard-weight %q (expected service=positive-integer)", value)
		}
		if selection == nil || !slices.Contains(selection.workspaceServices, service) {
			return nil, fmt.Errorf("--shard-weight names unknown workspace service %q", service)
		}
		weights[service] = weight
	}
	return weights, nil
}

func partitionTestReplay(plan *ReplayPlan, flags shardFlags, count int) (*testPartition, error) {
	if plan == nil || !slices.Equal(plan.Invocation.Phases, []string{ciPhaseTest}) {
		return nil, fmt.Errorf("test shards require a validated --plan for --phase test alone")
	}
	if !hasRunIdentity(flags.run) || count < 2 || count > 1024 {
		return nil, fmt.Errorf("test shards require --shard-run and 2 to 1024 runners")
	}
	weights, err := parseShardWeights(flags.weights, plan.Selection)
	if err != nil {
		return nil, err
	}
	budget, err := parseTestTimeout(flags.timeout)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(struct {
		Plan        *ReplayPlan
		Weights     map[string]int64
		TestTimeout string
	}{plan, weights, budget.String()})
	if err != nil {
		return nil, err
	}
	assignments, err := assignTestShards(plan.Tasks, weights, count)
	if err != nil {
		return nil, err
	}
	result := &testPartition{digest: artifactDigest(payload), tasks: make([][]ReplayTask, count)}
	for i, lane := range assignments {
		result.tasks[lane] = append(result.tasks[lane], plan.Tasks[i])
	}
	return result, nil
}

// Assign longest estimated tasks first. Break ties by replay order and shard
// index, then retain replay order inside each shard. Weights never select tasks.
func assignTestShards(tasks []ReplayTask, weights map[string]int64, count int) ([]int, error) {
	costs := make([]int64, len(tasks))
	order := make([]int, len(tasks))
	seen := map[string]bool{}
	for i := range tasks {
		task := &tasks[i]
		id := reportTaskID(task.Phase, task.Suite, task.Service.Service)
		if task.Phase != ciPhaseTest || len(task.Prerequisites) != 0 || seen[id] {
			return nil, fmt.Errorf("cannot shard duplicated or dependent test task %s", id)
		}
		seen[id] = true
		costs[i] = max(weights[task.Service.Service], 1)
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int { return cmp.Compare(costs[j], costs[i]) })
	loads := make([]int64, count)
	assignments := make([]int, len(tasks))
	for _, i := range order {
		lane := slices.Index(loads, slices.Min(loads))
		assignments[i] = lane
		loads[lane] += costs[i]
	}
	return assignments, nil
}
