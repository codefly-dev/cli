package run

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/cli/pkg/orchestration"
)

func TestServiceCommandReturnsErrors(t *testing.T) {
	if ServiceCmd.RunE == nil || ServiceCmd.Run != nil {
		t.Fatal("run service must return errors through RunE")
	}
	if err := ServiceCmd.Args(ServiceCmd, []string{"one", "two"}); err != nil {
		t.Fatalf("run service rejected two roots: %v", err)
	}
}

func TestRunServiceRejectsSingleRootFlagsWithSeveralRoots(t *testing.T) {
	roots := []string{"a/backend", "b/backend"}
	for _, test := range []struct {
		name        string
		servicePath string
		standAlone  bool
		want        string
	}{
		{name: "service path", servicePath: "services/backend", want: "--service-path"},
		{name: "stand alone", standAlone: true, want: "--stand-alone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateSingleRootFlags(roots, test.servicePath, test.standAlone)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateSingleRootFlags(%v) = %v, want an error naming %s", roots, err, test.want)
			}
			// The same flags are untouched on a run that names one root.
			if err := validateSingleRootFlags(roots[:1], test.servicePath, test.standAlone); err != nil {
				t.Fatalf("validateSingleRootFlags(one root) = %v, want nil", err)
			}
		})
	}
}

func TestServiceCommandIncludesRunProfileFlag(t *testing.T) {
	flag := ServiceCmd.Flags().Lookup("profile")
	if flag == nil {
		t.Fatal("run service has no --profile flag")
	}
	if flag.Usage != "Named workspace run profile" {
		t.Fatalf("--profile help = %q", flag.Usage)
	}
}

// TestServiceReadinessDeadlineNamesRequirement is the command regression: an
// unready run must finish at its readiness deadline and preserve the
// requirement that held it, rather than polling forever or returning only a
// bare context error.
func TestServiceReadinessDeadlineNamesRequirement(t *testing.T) {
	started := make(chan error)
	err := waitForServiceReadiness(
		context.Background(),
		&orchestration.Flow{},
		started,
		40*time.Millisecond,
		nil,
	)
	if err == nil {
		t.Fatal("expected an unready flow to reach its readiness deadline")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("readiness error = %v, want deadline exceeded", err)
	}
	if !errors.Is(err, errStackReadinessDeadline) || !strings.Contains(err.Error(), "stack readiness deadline reached after 40ms") {
		t.Fatalf("readiness error %q does not identify the stack-wide timeout", err)
	}
	if !strings.Contains(err.Error(), "flow not ready") ||
		!strings.Contains(err.Error(), string(orchestration.PredicateRequirements)) {
		t.Fatalf("readiness error %q does not name the unmet requirement", err)
	}
}

func TestServiceDeadlineKeepsAgentTimeout(t *testing.T) {
	started := make(chan error, 1)
	started <- context.DeadlineExceeded
	err := waitForServiceReadiness(t.Context(), &orchestration.Flow{}, started, time.Minute, nil)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errStackReadinessDeadline) {
		t.Fatalf("agent timeout wrongly attributed to stack deadline: %v", err)
	}
}

func TestHeadlessServiceCommandRejectsAmbiguousWorkspaceContext(t *testing.T) {
	t.Chdir("../../pkg/orchestration/testdata/module-layout")

	_, _, _, err := loadRequiredServiceForRun(t.Context(), nil, true)
	if err == nil {
		t.Fatal("headless service command accepted ambiguous workspace context")
	}
	if !strings.Contains(err.Error(), "pass the service name explicitly") ||
		!strings.Contains(err.Error(), "frontend") ||
		!strings.Contains(err.Error(), "gateway") {
		t.Fatalf("headless service command error = %q", err)
	}
}

func TestRunServiceOpenRequiresCLIServer(t *testing.T) {
	err := validateOpenDashboardFlag(true, false)
	if err == nil || err.Error() != "--open requires --cli-server" {
		t.Fatalf("validateOpenDashboardFlag(open, no cli-server) = %v, want %q", err, "--open requires --cli-server")
	}
	if err := validateOpenDashboardFlag(true, true); err != nil {
		t.Fatalf("validateOpenDashboardFlag(open, cli-server) = %v, want nil", err)
	}
	if err := validateOpenDashboardFlag(false, false); err != nil {
		t.Fatalf("validateOpenDashboardFlag(no open, no cli-server) = %v, want nil", err)
	}
}

func TestShouldIsolateInvocation(t *testing.T) {
	tests := []struct {
		name                string
		temporaryPorts      bool
		namingScopeExplicit bool
		want                bool
	}{
		{name: "disposable run takes an identity", temporaryPorts: true, want: true},
		{name: "stable run keeps the names it must find again"},
		{
			name:                "an explicit scope is the caller naming the run",
			temporaryPorts:      true,
			namingScopeExplicit: true,
		},
		{
			// `--naming-scope ""` clears a workspace-declared scope. Replacing
			// it with a generated one would answer a request for no scope with
			// a scope.
			name:                "an explicitly empty scope asks for no scope at all",
			temporaryPorts:      true,
			namingScopeExplicit: true,
		},
		{name: "a named stable run is untouched", namingScopeExplicit: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldIsolateInvocation(test.temporaryPorts, test.namingScopeExplicit); got != test.want {
				t.Fatalf("shouldIsolateInvocation(%v, %v) = %v, want %v",
					test.temporaryPorts, test.namingScopeExplicit, got, test.want)
			}
		})
	}
}

func TestSetupOnlyRunsDoNotWait(t *testing.T) {
	tests := []struct {
		name     string
		loadOnly bool
		initOnly bool
		want     bool
	}{
		{name: "normal", want: true},
		{name: "load only", loadOnly: true},
		{name: "init only", initOnly: true},
		{name: "both", loadOnly: true, initOnly: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldWaitForRun(tt.loadOnly, tt.initOnly); got != tt.want {
				t.Fatalf("shouldWaitForRun() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStartupHeartbeatDescribesTheWholePlan(t *testing.T) {
	const origin = "annotations/annotations"
	for _, test := range []struct {
		services []string
		want     string
	}{
		{[]string{origin}, "still starting annotations/annotations"},
		{[]string{"notes/web", "saas/frontend", origin}, "still starting the service run"},
		{nil, "still starting the service run"},
	} {
		if got := startupHeartbeat(test.services); got != test.want {
			t.Errorf("heartbeat for %v = %q, want %q", test.services, got, test.want)
		}
	}
}
