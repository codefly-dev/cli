package orchestration_test

import (
	"context"
	"testing"
	"time"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/core/wool"
	"github.com/stretchr/testify/require"
)

func TestPlaybookRunNoDependencies(t *testing.T) {
	ctx := context.Background()
	wool.SetGlobalLogLevel(wool.DEBUG)
	data := setup(t, orchestration.RuntimeStart, execOnInit())

	start := "management/organization"

	playbook, err := orchestration.NewPlaybook(ctx, data.world)

	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	// StopIfNeeded after run
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Type == orchestration.RuntimeStart
	})

	// Run
	err = playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	require.NoError(t, err)

	expected := createActionsWithRound(1, start, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
	require.Equal(t, expected, playbook.Executed())

}

func TestPlaybookRunNoDependenciesWithSignaller(t *testing.T) {
	ctx := context.Background()
	wool.SetGlobalLogLevel(wool.DEBUG)
	data := setup(t, orchestration.RuntimeStart, execOnInit())

	start := "management/organization"

	err := data.policy.Restrict(ctx, start)
	require.NoError(t, err)

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Type == orchestration.RuntimeStart {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	go func() {
		// We don't stopAfter
		_ = playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			expected := createActionsWithRound(1, start, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
			require.Equal(t, expected, playbook.Executed())
			return
		}
	}
}

func TestPlaybookPlaybookRunOneDependency(t *testing.T) {
	ctx := context.Background()
	data := setup(t, orchestration.RuntimeStart, execOnInit())

	start := "billing/accounts"
	org := "management/organization"

	err := data.policy.Restrict(ctx, start)
	require.NoError(t, err)

	playbook, err := orchestration.NewPlaybook(ctx, data.world)

	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	// StopIfNeeded after run
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Type == orchestration.RuntimeStart && action.Service == start
	})

	// Run
	err = playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	require.NoError(t, err)

	expected := createCombinedActionsWithRound(1, []string{org, start}, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
	require.Equal(t, expected, playbook.Executed())

}

func TestPlaybookRunTwoDependencies(t *testing.T) {
	ctx := context.Background()
	data := setup(t, orchestration.RuntimeStart, execOnInit())

	start := "web/gateway"
	accounts := "billing/accounts"
	org := "management/organization"

	{
		playbook, err := orchestration.NewPlaybook(ctx, data.world)

		require.NoError(t, err)

		playbook.WithPolicy(data.policy)

		playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
			return action.Type == orchestration.RuntimeLoad && action.Service == start
		})

		err = playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
		require.NoError(t, err)
		expected := createCombinedActionsWithRound(1, []string{org, accounts, start}, orchestration.RuntimeLoad)
		require.Equal(t, expected, playbook.Executed())
	}

	{
		playbook, err := orchestration.NewPlaybook(ctx, data.world)
		require.NoError(t, err)

		playbook.WithPolicy(data.policy)

		playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
			return action.Type == orchestration.RuntimeInit && action.Service == start
		})

		err = playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
		require.NoError(t, err)
		expected := createCombinedActionsWithRound(1, []string{org, accounts, start}, orchestration.RuntimeLoad, orchestration.RuntimeInit)
		require.Equal(t, expected, playbook.Executed())
	}

	{
		playbook, err := orchestration.NewPlaybook(ctx, data.world)
		require.NoError(t, err)
		playbook.WithPolicy(data.policy)

		playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
			return action.Type == orchestration.RuntimeStart && action.Service == start
		})

		err = playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
		require.NoError(t, err)
		expected := createCombinedActionsWithRound(1, []string{org, accounts, start}, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
		require.Equal(t, expected, playbook.Executed())
	}

}

func TestPlaybookRunNoDependenciesWithRestart(t *testing.T) {
	ctx, done := common.NewContext()
	defer done()
	wool.SetGlobalLogLevel(wool.DEBUG)
	data := setup(t, orchestration.RuntimeStart, execOnInitThenUpdated())

	start := "management/organization"

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)

	playbook.WithPolicy(data.policy)
	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Type == orchestration.RuntimeStart {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	stopped := make(chan error)
	go func() {
		// We don't stopAfter YET
		stopped <- playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	expected := createActionsWithRound(1, start, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			goto signalled
		}
	}
signalled:
	require.Equal(t, expected, playbook.Executed())

	// Now we will send a new action
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		// The signal is emitted before the worker checks stopAfter for the
		// current action. Under a slow scheduler (notably `go test -race` in
		// CI), installing this predicate can otherwise stop round 1 before
		// Seed has a chance to enqueue round 2.
		return action.Round >= 2 && action.Type == orchestration.RuntimeStart
	})

	err = playbook.Seed(ctx, orchestration.Action{Type: orchestration.RuntimeInit, Service: start})
	require.NoError(t, err)
	expected = append(expected, createActionsWithRound(2, start, orchestration.RuntimeInit, orchestration.RuntimeStart)...)

	require.NoError(t, awaitPlaybook(t, stopped), "the playbook ended in error, which the recorded actions alone would not show")
	require.Equal(t, expected, playbook.Executed())
}

func TestPlaybookRunOneDependencyWithRestartNoPropagation(t *testing.T) {
	ctx := context.Background()
	wool.SetGlobalLogLevel(wool.DEBUG)
	data := setup(t, orchestration.RuntimeStart, execOnInitThenUpdated())

	start := "billing/accounts"
	org := "management/organization"

	err := data.policy.Restrict(ctx, start)
	require.NoError(t, err)

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Type == orchestration.RuntimeStart && action.Service == start {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	stopped := make(chan error)
	go func() {
		// We don't stopAfter YET
		stopped <- playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	expected := createCombinedActionsWithRound(1, []string{org, start}, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			goto signalled
		}
	}
signalled:
	executed := playbook.Executed()
	require.Equal(t, expected, executed)

	// Now we will send a new action from the dependency of start
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Type == orchestration.RuntimeStart && action.Service == org
	})

	// Re-init the "root": organization
	// We shouldn't have any billing (start)

	err = playbook.Seed(ctx, orchestration.Action{Type: orchestration.RuntimeInit, Service: org})
	require.NoError(t, err)
	require.NoError(t, awaitPlaybook(t, stopped), "the playbook ended in error, which the recorded actions alone would not show")

	// New ones
	executed = playbook.Executed()[len(executed):]
	expected = createActionsWithRound(2, org, orchestration.RuntimeInit, orchestration.RuntimeStart)

	require.Equal(t, expected, executed)
}

func TestPlaybookRunOneDependencyWithRestartWithPropagation(t *testing.T) {
	ctx, done := common.NewContext()
	defer done()

	wool.SetGlobalLogLevel(wool.DEBUG)
	data := setup(t, orchestration.RuntimeStart, execOnInitThenPropagate())

	start := "billing/accounts"
	org := "management/organization"

	err := data.policy.Restrict(ctx, start)
	require.NoError(t, err)

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Type == orchestration.RuntimeStart && action.Service == start {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	stopped := make(chan error)
	go func() {
		// We don't stopAfter YET
		stopped <- playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			goto signalled
		}
	}
signalled:
	expected := createCombinedActionsWithRound(1, []string{org, start}, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
	executed := playbook.Executed()
	require.Equal(t, expected, executed)

	// Now we will send a new action from the dependency of start.
	// stopAfter predicate pins to Round>=2 so Work can't race: the signal
	// above fired INSIDE Work's action loop, which emits signal() then
	// checks stopAfter() on the same iteration. Without the round guard,
	// a slow scheduler (CI) lets this test's WithStoppingAfter land
	// between those two calls and the round-1 RuntimeStart on `start`
	// immediately trips stopAfter, exiting Work before Seed can enqueue
	// round 2.
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Round >= 2 && action.Type == orchestration.RuntimeStart && action.Service == start
	})

	err = playbook.Seed(ctx, orchestration.Action{Type: orchestration.RuntimeInit, Service: org})
	require.NoError(t, err)

	require.NoError(t, awaitPlaybook(t, stopped), "the playbook ended in error, which the recorded actions alone would not show")
	// New ones
	executed = playbook.Executed()[len(executed):]
	expected = createCombinedActionsWithRound(2, []string{org, start}, orchestration.RuntimeInit, orchestration.RuntimeStart)
	require.Equal(t, expected, executed)
}

func TestPlaybookRunTwoDependenciesWithRestartWithPropagation(t *testing.T) {
	ctx, done := common.NewContext()
	defer done()

	wool.SetGlobalLogLevel(wool.DEBUG)
	data := setup(t, orchestration.RuntimeStart, execOnInitThenPropagate())

	start := "web/gateway"
	accounts := "billing/accounts"
	org := "management/organization"

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Type == orchestration.RuntimeStart && action.Service == start {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	stopped := make(chan error)
	go func() {
		// We don't stopAfter YET
		stopped <- playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			goto signalled
		}
	}
signalled:
	expected := createCombinedActionsWithRound(1, []string{org, accounts, start}, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
	executed := playbook.Executed()
	require.Equal(t, expected, executed)

	// Round>=2 guard — same rationale as TestPlaybookRunOneDependency-
	// WithRestartWithPropagation above: the signal/stopAfter race in the
	// Work loop means we must not let the ongoing round-1 action trip
	// the new stopAfter predicate.
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Round >= 2 && action.Type == orchestration.RuntimeStart && action.Service == start
	})

	err = playbook.Seed(ctx, orchestration.Action{Type: orchestration.RuntimeInit, Service: org})
	require.NoError(t, err)

	require.NoError(t, awaitPlaybook(t, stopped), "the playbook ended in error, which the recorded actions alone would not show")
	// New ones
	executed = playbook.Executed()[len(executed):]
	// We propagate all

	expected = createCombinedActionsWithRound(2, []string{org, accounts, start}, orchestration.RuntimeInit, orchestration.RuntimeStart)
	require.Equal(t, expected, executed)
}

func TestPlaybookRunTwoDependenciesWithRestartWithPropagationInMiddleOnly(t *testing.T) {
	t.Skip("This test is not working as expected")
	ctx, done := common.NewContext()
	defer done()

	start := "web/gateway"
	accounts := "billing/accounts"
	org := "management/organization"

	wool.SetGlobalLogLevel(wool.DEBUG)

	exec := execOnInitThenPropagate()

	// We will propagate only for org after Init
	exec.onlyService = org

	data := setup(t, orchestration.RuntimeStart, exec)

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Type == orchestration.RuntimeStart && action.Service == start {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	stopped := make(chan error)
	go func() {
		// We don't stopAfter YET
		stopped <- playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			goto signalled
		}
	}
signalled:
	expected := createCombinedActionsWithRound(1, []string{org, accounts, start}, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
	executed := playbook.Executed()
	require.Equal(t, expected, executed)

	// Now we will send a new action from the dependency of start
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Type == orchestration.RuntimeStart && action.Service == accounts // We don't propagate all the way
	})

	// Re-init the "root": organization
	// Only org propagate so we shouldn't get any gateway
	err = playbook.Seed(ctx, orchestration.Action{Type: orchestration.RuntimeInit, Service: org})
	require.NoError(t, err)

	<-stopped
	// New ones
	executed = playbook.Executed()[len(executed):]

	expected = createCombinedActionsWithRound(2, []string{org, accounts}, orchestration.RuntimeInit, orchestration.RuntimeStart)
	require.Equal(t, expected, executed)
}

type onExecFailsOn struct {
	unique     string
	workingNow bool
	stage      orchestration.ActionType
}

func (o *onExecFailsOn) GetExecutor(ctx context.Context, action orchestration.Action) (orchestration.OutputProcessorFunc, error) {
	return func(ctx context.Context) (*orchestration.OutputProperty, error) {
		if action.Service == o.unique && action.Type == o.stage {
			if !o.workingNow {
				o.workingNow = true
				return orchestration.Pause(), nil
			} else {
				return orchestration.RequirePropagation(), nil
			}
		}
		return orchestration.OnInit(), nil
	}, nil
}

func execFailFirst(unique string, stage orchestration.ActionType) *onExecFailsOn {
	return &onExecFailsOn{
		unique: unique,
		stage:  stage,
	}
}

func TestErrorOnLoadNoDependencies(t *testing.T) {
	ctx := context.Background()
	wool.SetGlobalLogLevel(wool.DEBUG)
	start := "management/organization"

	data := setup(t, orchestration.RuntimeStart, execFailFirst(start, orchestration.RuntimeLoad))

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)

	playbook.WithPolicy(data.policy)

	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Failed {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	stopped := make(chan error)
	go func() {
		// We don't stopAfter YET
		stopped <- playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			goto signalled
		}
	}
signalled:
	expected := createCombinedActionsWithRound(1, []string{start}, orchestration.RuntimeLoad)
	executed := playbook.Executed()
	require.Equal(t, expected, executed)

	// Now we will send a new action from the dependency of start
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Type == orchestration.RuntimeStart && action.Service == start
	})

	err = playbook.Seed(ctx, orchestration.Action{Type: orchestration.RuntimeLoad, Service: start})
	require.NoError(t, err)

	// Bounded, and no more: the run is stopped by the test once the failure is
	// signalled, and what Begin answers then is not what this test is about.
	_ = awaitPlaybook(t, stopped)
	// New ones
	executed = playbook.Executed()[len(executed):]
	// We don't propagate to start
	expected = createCombinedActionsWithRound(2, []string{start}, orchestration.RuntimeLoad, orchestration.RuntimeInit, orchestration.RuntimeStart)
	require.Equal(t, expected, executed)

}

func TestErrorOnLoadOneDependency(t *testing.T) {
	ctx := context.Background()
	wool.SetGlobalLogLevel(wool.DEBUG)

	start := "billing/accounts"
	org := "management/organization"

	data := setup(t, orchestration.RuntimeStart, execFailFirst(org, orchestration.RuntimeInit))

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)
	playbook.WithPolicy(data.policy)

	playbook.WithSignallerFunc(func(_ *orchestration.Playbook, action orchestration.Action) *orchestration.Signal {
		if action.Failed {
			return &orchestration.Signal{}
		}
		return nil
	})

	// Run
	stopped := make(chan error)
	go func() {
		// We don't stopAfter YET
		stopped <- playbook.Begin(ctx, orchestration.Action{Type: orchestration.RuntimeBegin, Service: start})
	}()

	// Block on signal
	for {
		select {
		case <-playbook.Signals():
			goto signalled
		}
	}
signalled:
	expected := createCombinedActionsWithRound(1, []string{org, start}, orchestration.RuntimeLoad)
	// Fail at org
	expected = append(expected, createActionsWithRound(1, org, orchestration.RuntimeInit)...)
	executed := playbook.Executed()
	require.Equal(t, expected, executed)

	// Now we will send a new action from the dependency of start
	playbook.WithStoppingAfter(func(ctx context.Context, action orchestration.Action) bool {
		return action.Type == orchestration.RuntimeStart && action.Service == start
	})

	err = playbook.Seed(ctx, orchestration.Action{Type: orchestration.RuntimeInit, Service: org})
	require.NoError(t, err)

	// Bounded, and no more: the run is stopped by the test once the failure is
	// signalled, and what Begin answers then is not what this test is about.
	_ = awaitPlaybook(t, stopped)
	// New ones
	executed = playbook.Executed()[len(executed):]
	expected = createCombinedActionsWithRound(2, []string{org, start}, orchestration.RuntimeInit, orchestration.RuntimeStart)
	require.Equal(t, expected, executed)

}

// Begin became variadic so a multi-root run can seed one action per root. That
// also made "no actions" expressible, where it used to be a compile error — and
// an empty seed is silent: send() drops an empty group, so Work would sit on an
// action queue nothing will ever fill until the whole run is cancelled, which
// reads exactly like services that never come up. It must fail fast instead.
func TestPlaybookBeginRejectsAnEmptySeed(t *testing.T) {
	ctx := context.Background()
	data := setup(t, orchestration.RuntimeStart, execOnInit())

	playbook, err := orchestration.NewPlaybook(ctx, data.world)
	require.NoError(t, err)
	playbook.WithPolicy(data.policy)

	err = playbook.Begin(ctx)
	require.Error(t, err, "an empty seed must not hang the run")
	require.Contains(t, err.Error(), "no actions")
	require.Empty(t, playbook.Executed())
}

// awaitPlaybook waits for Begin's result, bounded: an action is recorded
// before it runs, so only the result tells a run that finished from one whose
// last action failed, and an unbounded wait turns a playbook that never ends
// into a package timeout with no failure of its own.
func awaitPlaybook(t *testing.T, stopped <-chan error) error {
	t.Helper()
	select {
	case err := <-stopped:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the playbook did not end within 30s")
		return nil
	}
}
