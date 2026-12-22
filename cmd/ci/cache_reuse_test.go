package ci

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codefly-dev/core/resources"
	"github.com/spf13/cobra"
)

const reuseTestReference = "refs/heads/main"

func TestVerifiedReuseExecutesColdThenReusesWarmAndInvalidatesOnInputChange(t *testing.T) {
	root, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")

	cold := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference))
	if cold.executed != 1 {
		t.Fatalf("cold run executed %d tasks, want 1", cold.executed)
	}
	if task := cold.task(t); task.Cache.Status != cacheStatusMiss || !task.Cache.Stored {
		t.Fatalf("cold cache = %q stored=%v (%s)", task.Cache.Status, task.Cache.Stored, task.Cache.StatusReason)
	}
	if cold.report.Summary.Passed != 1 || cold.report.Summary.Reused != 0 {
		t.Fatalf("cold summary = %#v", cold.report.Summary)
	}

	warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference))
	if warm.executed != 0 {
		t.Fatalf("warm run executed %d tasks, want 0", warm.executed)
	}
	task := warm.task(t)
	if task.Status != reportStatusReused || task.Cache.Status != cacheStatusHit {
		t.Fatalf("warm task = %s/%s (%s)", task.Status, task.Cache.Status, task.Cache.StatusReason)
	}
	if warm.report.Summary.Reused != 1 || warm.report.Summary.Passed != 0 {
		t.Fatalf("warm summary = %#v", warm.report.Summary)
	}
	if task.Cache.Reuse == nil {
		t.Fatal("reused task carries no reuse evidence")
	}
	if task.Cache.Reuse.Reference != reuseTestReference || task.Cache.Reuse.Run != "run-1" {
		t.Fatalf("reuse evidence = %#v", task.Cache.Reuse)
	}
	if task.Cache.Reuse.Identity != task.Cache.Key || task.Cache.Reuse.RecordedAt == "" {
		t.Fatalf("reuse evidence does not bind the matched identity: %#v", task.Cache.Reuse)
	}

	environment := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:bbb", reuseTestReference))
	if environment.executed != 1 {
		t.Fatal("a different execution environment reused a result")
	}

	for name, mutate := range map[string]func(){
		"target source": func() {
			writeCacheTestFile(t, filepath.Join(root, "modules", "management", "services", "consumer", "code", "consumer.txt"), "changed")
		},
		"unattributed repository file": func() {
			writeCacheTestFile(t, filepath.Join(root, "tools", "shared-fixture.json"), `{"seed":2}`)
		},
	} {
		mutate()
		runCacheTestGit(t, root, "add", "-A")
		changed := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference))
		if changed.executed != 1 {
			t.Fatalf("%s did not invalidate the reused result", name)
		}
	}
}

func TestVerifiedReuseReportsLookupAndPublicationSeparately(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")
	type diagnostics struct {
		Lookup      string `json:"lookup_reason"`
		Publication string `json:"publication_reason"`
		Legacy      string `json:"status_reason"`
	}
	read := func(reference string) (CacheIdentity, diagnostics) {
		t.Helper()
		engine := newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reference)
		result := runReuseGate(t, workspace, plan, engine)
		cache := result.task(t).Cache
		payload, err := json.Marshal(cache)
		if err != nil {
			t.Fatal(err)
		}
		var reasons diagnostics
		if err = json.Unmarshal(payload, &reasons); err != nil {
			t.Fatal(err)
		}
		return cache, reasons
	}
	const pull = "refs/pull/7/merge"
	// A read-only miss must explain both why the test ran and why it did
	// not seed the store. The legacy field still carries the last reason.
	pr, reasons := read(pull)
	if pr.Status != cacheStatusMiss || pr.Stored || !strings.Contains(reasons.Lookup, "no verified result") ||
		!strings.Contains(reasons.Publication, "untrusted reference") || reasons.Legacy != reasons.Publication {
		t.Fatalf("pull request miss: %s stored=%v diagnostics=%+v", pr.Status, pr.Stored, reasons)
	}
	main, seed := read(reuseTestReference)
	if main.Key != pr.Key || main.Status != cacheStatusMiss || !main.Stored || seed.Lookup != reasons.Lookup ||
		seed.Legacy != seed.Lookup || seed.Publication != "" {
		t.Fatalf("main publication: %s stored=%v diagnostics=%+v", main.Status, main.Stored, seed)
	}
	hit, warm := read(pull)
	if hit.Key != pr.Key || hit.Status != cacheStatusHit || hit.Stored || warm != (diagnostics{}) {
		t.Fatalf("verified hit: %s stored=%v diagnostics=%+v", hit.Status, hit.Stored, warm)
	}

	// A broken store must explain its read and write failures independently.
	store = filepath.Join(t.TempDir(), "not-a-directory")
	writeCacheTestFile(t, store, "file")
	broken, failures := read(reuseTestReference)
	if broken.Status != cacheStatusMiss || broken.Stored || !strings.Contains(failures.Lookup, "cannot be read") ||
		!strings.Contains(failures.Publication, "result was not published") || failures.Legacy != failures.Publication {
		t.Fatalf("broken store: %s stored=%v diagnostics=%+v", broken.Status, broken.Stored, failures)
	}
}

func TestVerifiedReusePublishesAndReusesWithoutAPreinstalledAgent(t *testing.T) {
	_, workspace := loadReuseFixtureWithoutAgents(t)
	stubCacheAgentInstall(t, writeCacheTestAgentBinary)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")

	cold := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference))
	if cold.executed != 1 || !cold.task(t).Cache.Stored {
		t.Fatalf("cold run on a machine without the agent = %#v", cold.task(t).Cache)
	}

	warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference))
	if warm.executed != 0 || warm.task(t).Status != reportStatusReused {
		t.Fatalf("warm run did not reuse: %#v", warm.task(t).Cache)
	}
}

func TestVerifiedReuseMatchesDefaultAndNamedTestSuites(t *testing.T) {
	stubTestInspection(t, nil, nil)
	_, workspace := loadReuseFixture(t)
	plan := cacheTestPlan(workspace, "management/consumer")
	store := t.TempDir()
	for _, suite := range []string{"", "unit", "integration"} {
		t.Run(firstNonEmpty(suite, "default"), func(t *testing.T) {
			options := []reuseGateOption{withReusePhase("test"), withReuseSuite(suite)}
			cold := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), options...)
			if cold.executed != 1 || !cold.task(t).Cache.Stored {
				t.Fatalf("new suite did not execute and publish: %#v", cold.task(t).Cache)
			}
			warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), options...)
			if warm.executed != 0 || warm.task(t).Status != reportStatusReused {
				t.Fatalf("matching suite did not reuse: %#v", warm.task(t).Cache)
			}
			if warm.task(t).ID != reportTaskID("test", suite, "management/consumer") {
				t.Fatalf("reused task ID = %q", warm.task(t).ID)
			}
		})
	}
}

func TestVerifiedReuseRestoresAndVerifiesRequiredArtifacts(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")
	artifact := filepath.Join("sbom", "management--consumer.cdx.json")
	payload := []byte("{\"bomFormat\":\"CycloneDX\"}\n")

	produce := func(ctx context.Context, _ *resources.Workspace, _ *resources.Module, _ *resources.Service) error {
		relative, err := writeCIArtifact(workspace, artifact, payload)
		if err != nil {
			return err
		}
		recordCIReportArtifact(ctx, &ReportArtifact{Kind: "cyclonedx-sbom", Subject: artifactSubjectSource, Path: relative, MediaType: "application/vnd.cyclonedx+json", SHA256: artifactDigest(payload)})
		return nil
	}
	cold := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReuseAction(produce), withReusePhase("sbom"))
	if cold.executed != 1 || !cold.task(t).Cache.Stored {
		t.Fatalf("cold sbom task = %#v", cold.task(t).Cache)
	}

	restored := filepath.Join(workspace.Dir(), ".codefly", "ci", artifact)
	if err := os.Remove(restored); err != nil {
		t.Fatal(err)
	}
	warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReusePhase("sbom"))
	if warm.executed != 0 {
		t.Fatal("warm sbom run executed instead of reusing")
	}
	content, err := os.ReadFile(restored)
	if err != nil {
		t.Fatalf("required artifact was not restored: %v", err)
	}
	if string(content) != string(payload) {
		t.Fatalf("restored artifact = %q", content)
	}
	if len(warm.task(t).Artifacts) != 1 || warm.task(t).Artifacts[0].SHA256 != artifactDigest(payload) {
		t.Fatalf("reused task artifacts = %#v", warm.task(t).Artifacts)
	}
	if warm.task(t).Artifacts[0].Subject != artifactSubjectSource {
		t.Fatalf("reused artifact lost its evidence subject: %#v", warm.task(t).Artifacts[0])
	}
}

func TestVerifiedReuseFallsBackToExecutionWhenEvidenceIsUnusable(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	plan := cacheTestPlan(workspace, "management/consumer")

	for name, unusable := range map[string]struct {
		damage func(t *testing.T, store string, record *ciResultRecord)
		reason string
	}{
		"forged signature": {reason: "not authentic", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Signature = "hmac-sha256:" + strings.Repeat("00", 32)
			writeReuseRecord(t, store, record)
		}},
		"untrusted producing reference": {reason: "untrusted reference", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Reference = "refs/pull/7/merge"
			resignReuseRecord(t, store, record)
		}},
		"missing run": {reason: "no traceable producing run", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Run = ""
			resignReuseRecord(t, store, record)
		}},
		"separator-only run": {reason: "no traceable producing run", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Run = "/"
			resignReuseRecord(t, store, record)
		}},
		"missing task": {reason: "does not match the requested task", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Task = ""
			resignReuseRecord(t, store, record)
		}},
		"different task": {reason: "does not match the requested task", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Task = "compile:management/worker"
			resignReuseRecord(t, store, record)
		}},
		"different phase": {reason: "does not match the requested task", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Phase = "lint"
			resignReuseRecord(t, store, record)
		}},
		"different suite": {reason: "does not match the requested task", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Suite = "integration"
			resignReuseRecord(t, store, record)
		}},
		"different service": {reason: "does not match the requested task", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Service = "management/worker"
			resignReuseRecord(t, store, record)
		}},
		"future success": {reason: "too far in the future", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.RecordedAt = formatReportTime(time.Now().Add(time.Hour))
			resignReuseRecord(t, store, record)
		}},
		"recorded failure": {reason: "not a success", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.Outcome = "failed"
			resignReuseRecord(t, store, record)
		}},
		"incompatible identity contract": {reason: "different identity contract", damage: func(t *testing.T, store string, record *ciResultRecord) {
			record.IdentitySchema = cacheIdentitySchemaVersion + 1
			resignReuseRecord(t, store, record)
		}},
		// A correctly signed record in the previous on-disk shape must be refused
		// for its schema, never for its signature: the reader adds a field the
		// writer never encoded, so the recomputed MAC cannot match, and reporting
		// that as "not authentic" would make an honest record look forged.
		"legacy record shape": {reason: "schema is incompatible", damage: func(t *testing.T, store string, record *ciResultRecord) {
			writeLegacyReuseRecord(t, store, record)
		}},
		"malformed record": {reason: "cannot be read", damage: func(t *testing.T, store string, record *ciResultRecord) {
			writeCacheTestFile(t, (&ciResultStore{root: store}).recordPath(record.Identity), "{not json")
		}},
		"vanished artifact": {reason: "restore artifact", damage: func(t *testing.T, store string, record *ciResultRecord) {
			path, err := (&ciResultStore{root: store}).blobPath(record.Evidence.Artifacts[0].SHA256)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		"tampered artifact": {reason: "restore artifact", damage: func(t *testing.T, store string, record *ciResultRecord) {
			path, err := (&ciResultStore{root: store}).blobPath(record.Evidence.Artifacts[0].SHA256)
			if err != nil {
				t.Fatal(err)
			}
			writeCacheTestFile(t, path, "replaced payload")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			store := t.TempDir()
			payload := []byte("evidence\n")
			produce := func(ctx context.Context, _ *resources.Workspace, _ *resources.Module, _ *resources.Service) error {
				relative, err := writeCIArtifact(workspace, filepath.Join("sbom", "evidence.json"), payload)
				if err != nil {
					return err
				}
				recordCIReportArtifact(ctx, &ReportArtifact{Kind: "cyclonedx-sbom", Path: relative, SHA256: artifactDigest(payload)})
				return nil
			}
			cold := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReuseAction(produce))
			if !cold.task(t).Cache.Stored {
				t.Fatalf("cold run did not publish: %#v", cold.task(t).Cache)
			}
			unusable.damage(t, store, readReuseRecord(t, store, cold.task(t).Cache.Key))

			warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReuseAction(produce))
			if warm.executed != 1 {
				t.Fatalf("%s was accepted as a verified result", name)
			}
			if warm.task(t).Status != reportStatusPassed {
				t.Fatalf("task status = %s", warm.task(t).Status)
			}
			if warm.task(t).Cache.Status != cacheStatusMiss {
				t.Fatalf("%s was not reported as an unusable record: %#v", name, warm.task(t).Cache)
			}
			if !strings.Contains(warm.task(t).Cache.StatusReason, unusable.reason) {
				t.Fatalf("%s rejected for the wrong reason: got %q, want it to mention %q",
					name, warm.task(t).Cache.StatusReason, unusable.reason)
			}
		})
	}
}

func TestVerifiedReuseNeverPublishesFromUntrustedReference(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")

	pull := newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", "refs/pull/7/merge")
	run := runReuseGate(t, workspace, plan, pull)
	if run.executed != 1 {
		t.Fatal("pull-request run did not execute")
	}
	if run.task(t).Cache.Stored {
		t.Fatal("pull-request run published a result")
	}
	if record, err := (&ciResultStore{root: store}).lookup(run.task(t).Cache.Key); err != nil || record != nil {
		t.Fatalf("untrusted run seeded the store: %#v %v", record, err)
	}
}

func TestVerifiedReuseAlwaysReExecutesTimeSensitiveAudits(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")

	cold := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReusePhase("audit"))
	if cold.executed != 1 {
		t.Fatal("cold audit did not execute")
	}
	warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReusePhase("audit"))
	if warm.executed != 1 {
		t.Fatal("audit reused a result without advisory freshness")
	}
	if warm.task(t).Cache.Status != cacheStatusIneligible || !strings.Contains(warm.task(t).Cache.StatusReason, "changes independently") {
		t.Fatalf("audit rejection = %#v", warm.task(t).Cache)
	}
}

func TestVerifiedReuseExpiresResultsOlderThanTheConfiguredWindow(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")

	cold := newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference)
	cold.maxAge = time.Hour
	cold.now = func() time.Time { return time.Date(2026, time.July, 16, 12, 0, 0, 0, time.UTC) }
	if runReuseGate(t, workspace, plan, cold).executed != 1 {
		t.Fatal("cold run did not execute")
	}

	expired := newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference)
	expired.maxAge = time.Hour
	expired.now = func() time.Time { return time.Date(2026, time.July, 16, 14, 0, 0, 0, time.UTC) }
	warm := runReuseGate(t, workspace, plan, expired)
	if warm.executed != 1 {
		t.Fatal("an expired result was reused")
	}
	if !strings.Contains(warm.task(t).Cache.StatusReason, "older than") {
		t.Fatalf("expiry reason = %q", warm.task(t).Cache.StatusReason)
	}
}

func TestVerifiedReuseRequiresAnExplicitTrustAndEnvironmentScope(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	t.Setenv(ciResultKeyVariable, "reuse-test-signing-key")
	store := t.TempDir()
	complete := ciReuseFlags{
		run:               "run-1",
		enabled:           true,
		store:             store,
		environment:       "runner@sha256:aaa",
		reference:         reuseTestReference,
		trustedReferences: []string{reuseTestReference},
		maxAge:            time.Hour,
	}
	for name, mutate := range map[string]func(flags *ciReuseFlags){
		"store":       func(flags *ciReuseFlags) { flags.store = "" },
		"environment": func(flags *ciReuseFlags) { flags.environment = "" },
		"trust scope": func(flags *ciReuseFlags) { flags.trustedReferences = nil },
	} {
		flags := complete
		mutate(&flags)
		if _, err := newCIResultReuse(context.Background(), workspace, &flags); err == nil {
			t.Fatalf("reuse accepted an unbounded %s", name)
		}
	}
	t.Setenv(ciResultKeyVariable, "")
	if _, err := newCIResultReuse(context.Background(), workspace, &complete); err == nil {
		t.Fatal("reuse accepted unauthenticated records")
	}
}

func TestVerifiedReusePublisherRequiresRunProvenance(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	t.Setenv(ciResultKeyVariable, "reuse-test-signing-key")
	t.Setenv("CODEFLY_CI_RUN", "")
	flags := ciReuseFlags{
		enabled: true, store: t.TempDir(), environment: "runner@sha256:aaa",
		reference: reuseTestReference, trustedReferences: []string{reuseTestReference},
		maxAge: time.Hour,
	}
	// Missing run provenance withholds publication. It must never abort the run:
	// a protected-reference run that cannot publish still has to verify
	// everything it was asked to, rather than going red with nothing executed.
	reuse, err := newCIResultReuse(context.Background(), workspace, &flags)
	if err != nil {
		t.Fatalf("missing run provenance aborted the run instead of withholding publication: %v", err)
	}
	if reuse.publishes() || !strings.Contains(reuse.publishBlockedReason(), "run provenance") {
		t.Fatalf("publish refusal = %v %q", reuse.publishes(), reuse.publishBlockedReason())
	}

	// A value made only of separators is what the documented
	// "$GITHUB_RUN_ID/$GITHUB_RUN_ATTEMPT" collapses to off GitHub Actions. It
	// identifies no run and must not satisfy the provenance requirement.
	flags.run = "/"
	reuse, err = newCIResultReuse(context.Background(), workspace, &flags)
	if err != nil {
		t.Fatal(err)
	}
	if reuse.publishes() || !strings.Contains(reuse.publishBlockedReason(), "run provenance") {
		t.Fatalf("separator-only run accepted as provenance: %v %q", reuse.publishes(), reuse.publishBlockedReason())
	}

	flags.run = ""
	flags.reference = "refs/pull/7/merge"
	reuse, err = newCIResultReuse(context.Background(), workspace, &flags)
	if err != nil {
		t.Fatalf("read-only reuse needs no publishing run: %v", err)
	}
	if !strings.Contains(reuse.publishBlockedReason(), "untrusted reference") {
		t.Fatalf("untrusted reference refusal = %q", reuse.publishBlockedReason())
	}

	flags.reference = reuseTestReference
	t.Setenv("CODEFLY_CI_RUN", "hosted-run-123/attempt-2")
	reuse, err = newCIResultReuse(context.Background(), workspace, &flags)
	if err != nil || reuse.run != "hosted-run-123/attempt-2" {
		t.Fatalf("publisher run from environment = %v, %v", reuse, err)
	}
	if !reuse.publishes() {
		t.Fatalf("complete provenance still refused: %q", reuse.publishBlockedReason())
	}
}

// A run without traceable provenance must still execute and pass every task,
// reporting why nothing was published. Aborting at construction would take a
// protected reference red with no tests run at all.
func TestVerifiedReuseWithoutRunProvenanceStillExecutesAndWithholdsPublication(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")
	t.Setenv(ciResultKeyVariable, "reuse-test-signing-key")

	reuse, err := newCIResultReuse(context.Background(), workspace, &ciReuseFlags{
		enabled: true, store: store, environment: "runner@sha256:aaa",
		reference: reuseTestReference, trustedReferences: []string{reuseTestReference},
		run: "/", maxAge: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	run := runReuseGate(t, workspace, plan, reuse)
	if run.executed != 1 {
		t.Fatalf("run without provenance executed %d tasks, want 1", run.executed)
	}
	if run.task(t).Status != reportStatusPassed {
		t.Fatalf("task status = %s", run.task(t).Status)
	}
	if run.task(t).Cache.Stored {
		t.Fatal("a run without traceable provenance published a result")
	}
	if !strings.Contains(run.task(t).Cache.StatusReason, "run provenance") {
		t.Fatalf("withheld-publication reason = %q", run.task(t).Cache.StatusReason)
	}
	if record, err := (&ciResultStore{root: store}).lookup(run.task(t).Cache.Key); err != nil || record != nil {
		t.Fatalf("run without provenance seeded the store: %#v %v", record, err)
	}
}

// Ordinary NTP skew between a publisher and a consumer must not destroy reuse,
// but a badly wrong clock must not extend the freshness window either.
func TestVerifiedReuseToleratesOrdinaryClockSkewButNotABadlyWrongClock(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	plan := cacheTestPlan(workspace, "management/consumer")

	for name, skew := range map[string]time.Duration{
		"publisher a second fast":          time.Second,
		"publisher just inside tolerance":  ciReuseClockSkewTolerance - time.Minute,
		"publisher just outside tolerance": ciReuseClockSkewTolerance + time.Minute,
		"publisher an hour fast":           time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			store := t.TempDir()
			publisher := newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference)
			publisher.now = func() time.Time { return time.Now().Add(skew) }
			if cold := runReuseGate(t, workspace, plan, publisher); !cold.task(t).Cache.Stored {
				t.Fatalf("publisher did not store: %#v", cold.task(t).Cache)
			}

			warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference))
			if skew <= ciReuseClockSkewTolerance {
				if warm.executed != 0 || warm.task(t).Status != reportStatusReused {
					t.Fatalf("ordinary skew of %v destroyed reuse: executed=%d reason=%q",
						skew, warm.executed, warm.task(t).Cache.StatusReason)
				}
				return
			}
			if warm.executed != 1 {
				t.Fatalf("a clock %v fast extended the freshness window", skew)
			}
			if !strings.Contains(warm.task(t).Cache.StatusReason, "too far in the future") {
				t.Fatalf("skew rejection reason = %q", warm.task(t).Cache.StatusReason)
			}
		})
	}
}

func TestCIResultStorePublishesCompleteRecordsUnderConcurrency(t *testing.T) {
	store := &ciResultStore{root: t.TempDir()}
	payloads := [][]byte{[]byte("first"), []byte("second"), []byte("third")}
	var wait sync.WaitGroup
	for index, payload := range payloads {
		wait.Add(1)
		go func() {
			defer wait.Done()
			record := &ciResultRecord{
				Schema:         ciResultRecordSchema,
				EvidenceFormat: ciResultEvidenceFormat,
				IdentitySchema: cacheIdentitySchemaVersion,
				Identity:       "sha256:shared",
				Outcome:        ciResultOutcomePass,
				RecordedAt:     formatReportTime(time.Now()),
				Run:            string(rune('a' + index)),
				Evidence:       ciResultEvidence{Artifacts: []ReportArtifact{{Path: "a.json", SHA256: artifactDigest(payload)}}},
			}
			if err := store.publish(record, map[string][]byte{artifactDigest(payload): payload}); err != nil {
				t.Error(err)
			}
		}()
	}
	wait.Wait()

	record, err := store.lookup("sha256:shared")
	if err != nil || record == nil {
		t.Fatalf("lookup = %#v %v", record, err)
	}
	if record.Outcome != ciResultOutcomePass || len(record.Evidence.Artifacts) != 1 {
		t.Fatalf("published record is partial: %#v", record)
	}
	if _, err := store.blob(record.Evidence.Artifacts[0].SHA256); err != nil {
		t.Fatalf("published record names an unreadable artifact: %v", err)
	}
}

func TestCIResultStoreRefusesArtifactsThatDoNotMatchTheirDigest(t *testing.T) {
	store := &ciResultStore{root: t.TempDir()}
	record := &ciResultRecord{Schema: ciResultRecordSchema, Identity: "sha256:mismatch", Outcome: ciResultOutcomePass}
	err := store.publish(record, map[string][]byte{artifactDigest([]byte("declared")): []byte("actual")})
	if err == nil {
		t.Fatal("store published an artifact that does not match its digest")
	}
	if found, lookupErr := store.lookup("sha256:mismatch"); lookupErr != nil || found != nil {
		t.Fatal("a refused publication left a record behind")
	}
}

type reuseGateResult struct {
	report   Report
	executed int
}

func (result reuseGateResult) task(t *testing.T) ReportTask {
	t.Helper()
	if len(result.report.Tasks) != 1 {
		t.Fatalf("report task count = %d, want 1", len(result.report.Tasks))
	}
	return result.report.Tasks[0]
}

type reuseGateOption func(*reuseGateSettings)

type reuseGateSettings struct {
	suite  string
	phase  string
	action Action
}

func withReusePhase(phase string) reuseGateOption {
	return func(settings *reuseGateSettings) { settings.phase = phase }
}

func withReuseSuite(suite string) reuseGateOption {
	return func(settings *reuseGateSettings) { settings.suite = suite }
}

func withReuseAction(action Action) reuseGateOption {
	return func(settings *reuseGateSettings) { settings.action = action }
}

func runReuseGate(t *testing.T, workspace *resources.Workspace, plan *Plan, reuse *ciResultReuse, options ...reuseGateOption) reuseGateResult {
	t.Helper()
	settings := reuseGateSettings{phase: "compile"}
	for _, option := range options {
		option(&settings)
	}
	executed := 0
	action := settings.action
	wrapped := func(ctx context.Context, workspace *resources.Workspace, module *resources.Module, service *resources.Service) error {
		executed++
		if action == nil {
			return nil
		}
		return action(ctx, workspace, module, service)
	}
	reporter, err := newCIReporter(plan, "codefly ci run", "1.2.3", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	reporter.reuse = reuse
	scheduleOptions := ScheduleOptions{Jobs: 1, FailFast: true, Phase: settings.phase, Suite: settings.suite, RuntimeContext: "native", Reporter: reporter}
	if err := WithPlanOptions(context.Background(), workspace, plan, wrapped, scheduleOptions); err != nil {
		t.Fatal(err)
	}
	return reuseGateResult{report: reporter.Finalize(nil), executed: executed}
}

func newReuseTestEngine(t *testing.T, workspace *resources.Workspace, store, environment, reference string) *ciResultReuse {
	t.Helper()
	t.Setenv(ciResultKeyVariable, "reuse-test-signing-key")
	reuse, err := newCIResultReuse(context.Background(), workspace, &ciReuseFlags{
		enabled:           true,
		store:             store,
		environment:       environment,
		reference:         reference,
		trustedReferences: []string{reuseTestReference},
		run:               "run-1",
		maxAge:            time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reuse
}

func loadReuseFixture(t *testing.T) (string, *resources.Workspace) {
	t.Helper()
	root, workspace := loadReuseFixtureWithoutAgents(t)
	installReuseFixtureAgents(t, workspace)
	return root, workspace
}

// loadReuseFixtureWithoutAgents is the fixture as a machine that has only ever
// installed the CLI sees it: the pinned agents are not in the local cache.
func loadReuseFixtureWithoutAgents(t *testing.T) (string, *resources.Workspace) {
	t.Helper()
	root, workspace := loadSchedulerFixture(t)
	t.Setenv("CODEFLY_HOME", t.TempDir())
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || entry.Name() != resources.ServiceConfigurationName {
			return walkErr
		}
		payload, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		return os.WriteFile(path, []byte(strings.ReplaceAll(string(payload), "kind: runtime::service", "kind: codefly:service")), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	workspace, err := resources.LoadWorkspaceFromDir(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	runCacheTestGit(t, root, "init")
	runCacheTestGit(t, root, "add", "-A")
	return root, workspace
}

func installReuseFixtureAgents(t *testing.T, workspace *resources.Workspace) {
	t.Helper()
	ctx := context.Background()
	services, _, err := loadPlanInventory(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range services {
		if record.service.Agent == nil {
			continue
		}
		if err := writeCacheTestAgentBinary(ctx, record.service.Agent); err != nil {
			t.Fatal(err)
		}
	}
}

func readReuseRecord(t *testing.T, store, identity string) *ciResultRecord {
	t.Helper()
	record, err := (&ciResultStore{root: store}).lookup(identity)
	if err != nil || record == nil {
		t.Fatalf("published record is missing: %#v %v", record, err)
	}
	return record
}

// legacyResultArtifact is ReportArtifact as it was encoded before evidence
// named a subject, and legacyResultRecord is the record that carried it.
type legacyResultArtifact struct {
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	MediaType string `json:"media_type,omitempty"`
	SHA256    string `json:"sha256"`
}

type legacyResultEvidence struct {
	Audit     *ReportAudit           `json:"audit,omitempty"`
	Drift     *ReportDrift           `json:"drift,omitempty"`
	Artifacts []legacyResultArtifact `json:"artifacts"`
}

type legacyResultRecord struct {
	Schema         string               `json:"schema"`
	IdentitySchema int                  `json:"identity_schema_version"`
	Identity       string               `json:"identity"`
	Task           string               `json:"task"`
	Phase          string               `json:"phase"`
	Suite          string               `json:"suite,omitempty"`
	Service        string               `json:"service,omitempty"`
	Outcome        string               `json:"outcome"`
	Reference      string               `json:"reference"`
	Run            string               `json:"run"`
	Revision       string               `json:"revision,omitempty"`
	Environment    string               `json:"environment"`
	RecordedAt     string               `json:"recorded_at"`
	Evidence       legacyResultEvidence `json:"evidence"`
	Signature      string               `json:"signature"`
}

// writeLegacyReuseRecord republishes a record in the pre-subject shape, signed
// the way the binary that wrote that shape would have signed it, so the reader
// under test faces a genuinely legacy record rather than a mutated field.
func writeLegacyReuseRecord(t *testing.T, store string, record *ciResultRecord) {
	t.Helper()
	legacy := legacyResultRecord{
		Schema:         "codefly.ci-result/v1",
		IdentitySchema: record.IdentitySchema,
		Identity:       record.Identity,
		Task:           record.Task,
		Phase:          record.Phase,
		Suite:          record.Suite,
		Service:        record.Service,
		Outcome:        record.Outcome,
		Reference:      record.Reference,
		Run:            record.Run,
		Revision:       record.Revision,
		Environment:    record.Environment,
		RecordedAt:     record.RecordedAt,
		Evidence: legacyResultEvidence{
			Audit:     record.Evidence.Audit,
			Drift:     record.Evidence.Drift,
			Artifacts: []legacyResultArtifact{},
		},
	}
	for _, artifact := range record.Evidence.Artifacts {
		legacy.Evidence.Artifacts = append(legacy.Evidence.Artifacts, legacyResultArtifact{
			Kind:      artifact.Kind,
			Path:      artifact.Path,
			MediaType: artifact.MediaType,
			SHA256:    artifact.SHA256,
		})
	}
	unsigned := legacy
	unsigned.Signature = ""
	payload, err := json.Marshal(&unsigned)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte("reuse-test-signing-key"))
	mac.Write(payload)
	legacy.Signature = ciResultSignatureAlg + ":" + hex.EncodeToString(mac.Sum(nil))
	encoded, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, (&ciResultStore{root: store}).recordPath(record.Identity), string(encoded))
}

func resignReuseRecord(t *testing.T, store string, record *ciResultRecord) {
	t.Helper()
	signature, err := record.sign([]byte("reuse-test-signing-key"))
	if err != nil {
		t.Fatal(err)
	}
	record.Signature = signature
	writeReuseRecord(t, store, record)
}

func writeReuseRecord(t *testing.T, store string, record *ciResultRecord) {
	t.Helper()
	payload, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeCacheTestFile(t, (&ciResultStore{root: store}).recordPath(record.Identity), string(payload))
}

func TestVerifiedReuseIsScopedToTheAffectedServiceGate(t *testing.T) {
	reuseFlagNames := []string{"reuse-results", "reuse-store", "reuse-environment", "reuse-reference", "reuse-trusted-reference", "reuse-run", "reuse-max-age", "reuse-audit-max-age"}
	for _, name := range reuseFlagNames {
		if RunCmd.Flags().Lookup(name) == nil {
			t.Fatalf("ci run is missing %s", name)
		}
	}
	for _, command := range []*cobra.Command{BuildCmd, TestCmd, LintCmd, CompileCmd, PushCmd, DeployCmd} {
		for _, name := range reuseFlagNames {
			if command.Flags().Lookup(name) != nil {
				t.Fatalf("ci %s exposes %s: release and single-phase gates must keep full execution", command.Name(), name)
			}
		}
	}
}

func TestVerifiedReuseNeverReplacesWorkspaceVerification(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")

	executions := 0
	for range 2 {
		reporter, err := newCIReporter(plan, "codefly ci run", "1.2.3", time.Now)
		if err != nil {
			t.Fatal(err)
		}
		reporter.reuse = newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference)
		err = runReportedWorkspacePhase(context.Background(), reporter, workspace, "sync-drift", func(context.Context) error {
			executions++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		report := reporter.Finalize(nil)
		if report.Tasks[0].Status != reportStatusPassed {
			t.Fatalf("workspace verification status = %s", report.Tasks[0].Status)
		}
	}
	if executions != 2 {
		t.Fatalf("workspace verification ran %d times, want 2", executions)
	}
}

func TestReuseEligibilityRejectsAnyUnboundInput(t *testing.T) {
	complete := CacheIdentity{
		SchemaVersion: cacheIdentitySchemaVersion,
		Key:           "sha256:complete",
		Status:        cacheStatusIdentityOnly,
		Inputs: CacheIdentityInput{
			Environment:    "runner@sha256:aaa",
			CLIDigest:      "sha256:cli",
			RepositoryRest: "sha256:rest",
			Agent:          CacheAgentInput{Digest: "sha256:agent"},
		},
	}
	if eligible, reason := complete.reuseEligibility(); !eligible {
		t.Fatalf("complete identity rejected: %s", reason)
	}
	for name, mutate := range map[string]func(identity *CacheIdentity){
		"older identity contract": func(identity *CacheIdentity) {
			identity.SchemaVersion = cacheIdentitySchemaVersion - 1
		},
		"unavailable key": func(identity *CacheIdentity) { identity.Key = "" },
		"unresolved input": func(identity *CacheIdentity) {
			identity.Limitations = []string{"resolved agent binary is not installed"}
		},
		"unnamed environment": func(identity *CacheIdentity) { identity.Inputs.Environment = "" },
		"unbound repository remainder": func(identity *CacheIdentity) {
			identity.Inputs.RepositoryRest = ""
		},
		"unbound CLI binary":   func(identity *CacheIdentity) { identity.Inputs.CLIDigest = "" },
		"unbound agent binary": func(identity *CacheIdentity) { identity.Inputs.Agent.Digest = "" },
	} {
		identity := complete
		mutate(&identity)
		eligible, reason := identity.reuseEligibility()
		if eligible {
			t.Fatalf("%s was accepted as a reusable identity", name)
		}
		if reason == "" {
			t.Fatalf("%s was rejected without a reason", name)
		}
	}
}

func TestVerifiedReuseNeverStandsOnUnrecordedBuildOutputs(t *testing.T) {
	_, workspace := loadReuseFixture(t)
	store := t.TempDir()
	plan := cacheTestPlan(workspace, "management/consumer")

	build := string(resources.PhaseBuild)
	cold := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReusePhase(build))
	for _, task := range cold.report.Tasks {
		if task.Cache.Stored {
			t.Fatalf("build task %s published an unrestorable result", task.ID)
		}
	}
	warm := runReuseGate(t, workspace, plan, newReuseTestEngine(t, workspace, store, "runner@sha256:aaa", reuseTestReference), withReusePhase(build))
	if warm.executed != cold.executed {
		t.Fatal("build reused a result whose container images Codefly never recorded")
	}
	for _, task := range warm.report.Tasks {
		if task.Cache.Status != cacheStatusIneligible {
			t.Fatalf("build task %s reuse status = %#v", task.ID, task.Cache)
		}
	}
}
