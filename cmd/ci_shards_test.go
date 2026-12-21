package cmd

import (
	"bytes"
	"strings"
	"testing"
)

func TestCIShardHelp(t *testing.T) {
	command, _, err := RootCmd.Find([]string{"ci", "verify-shards"})
	if err != nil || command.Name() != "verify-shards" {
		t.Fatalf("verify-shards missing: %v", err)
	}
	var help bytes.Buffer
	before := command.OutOrStdout()
	command.SetOut(&help)
	t.Cleanup(func() { command.SetOut(before) })
	if err = command.Help(); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"--plan", "--shard-run", "--shard-weight", "--report-sha256", "--test-timeout", "trusted job output", "$GITHUB_RUN_ID", "stable across retries"} {
		if !strings.Contains(help.String(), part) {
			t.Errorf("help omits %q", part)
		}
	}
	run, _, err := RootCmd.Find([]string{"ci", "run"})
	if err != nil || run.Flags().Lookup("test-shard") == nil {
		t.Errorf("missing ci run --test-shard: %v", err)
	}
}
