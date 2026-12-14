package ci

import "testing"

func TestTestRequestForSuitePropagatesFailFast(t *testing.T) {
	req := testRequestForSuite("integration", true)
	if req.GetSuite() != "integration" {
		t.Fatalf("suite = %q, want integration", req.GetSuite())
	}
	if !req.GetFailFast() {
		t.Fatal("CI fail-fast was not propagated to the runtime request")
	}

	defaultReq := testRequestForSuite("", false)
	if defaultReq.GetFailFast() {
		t.Fatal("fail-fast must remain disabled when the caller opts out")
	}
}

func TestTestRequestForSuiteForwardsTheTestTimeout(t *testing.T) {
	t.Cleanup(func() { ciTestTimeout = "" })

	if got := testRequestForSuite("", false).GetTimeout(); got != "" {
		t.Fatalf("timeout = %q, want empty so the agent keeps its own budget", got)
	}
	ciTestTimeout = "45m"
	if got := testRequestForSuite("integration", true).GetTimeout(); got != "45m" {
		t.Fatalf("timeout = %q, want 45m forwarded to the agent", got)
	}
}

func TestValidateTestTimeoutRefusesWhatNoAgentCouldHonour(t *testing.T) {
	for _, accepted := range []string{"", "45m", "1h30m", "90s"} {
		if err := validateTestTimeout(accepted); err != nil {
			t.Errorf("validateTestTimeout(%q) = %v, want accepted", accepted, err)
		}
	}
	for _, refused := range []string{"45", "soon", "0s", "-5m"} {
		if err := validateTestTimeout(refused); err == nil {
			t.Errorf("validateTestTimeout(%q) accepted, want refused", refused)
		}
	}
}
