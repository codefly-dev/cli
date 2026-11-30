package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixtureFile = "modules/backend/services/api/hello.txt"

func TestSourceFileRoundTrip(t *testing.T) {
	t.Chdir(writeWorkspace(t))
	ctx := context.Background()
	p := New()

	if err := p.WriteFile(ctx, fixtureFile, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	data, err := p.ReadFile(ctx, fixtureFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hi" {
		t.Errorf("read = %q, want hi", data)
	}

	// CreateFile must refuse to overwrite an existing file.
	if err := p.CreateFile(ctx, fixtureFile, []byte("x")); err == nil {
		t.Error("CreateFile should refuse to overwrite an existing file")
	}
}

func TestApplyEditReplacesAndReportsMisses(t *testing.T) {
	t.Chdir(writeWorkspace(t))
	ctx := context.Background()
	p := New()

	if err := p.WriteFile(ctx, fixtureFile, []byte("hi there")); err != nil {
		t.Fatal(err)
	}
	if err := p.ApplyEdit(ctx, Edit{Path: fixtureFile, OldText: "hi", NewText: "bye"}); err != nil {
		t.Fatal(err)
	}
	data, _ := p.ReadFile(ctx, fixtureFile)
	if string(data) != "bye there" {
		t.Errorf("after edit = %q, want %q", data, "bye there")
	}

	// A non-matching edit must error, never pass silently.
	if err := p.ApplyEdit(ctx, Edit{Path: fixtureFile, OldText: "zzz", NewText: "x"}); err == nil {
		t.Error("ApplyEdit should error when OldText is not found")
	}
}

func TestSearchFindsContent(t *testing.T) {
	t.Chdir(writeWorkspace(t))
	ctx := context.Background()
	p := New()

	if err := p.WriteFile(ctx, fixtureFile, []byte("needle in a haystack")); err != nil {
		t.Fatal(err)
	}
	hits, err := p.Search(ctx, SearchRequest{Query: "needle"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("expected at least one search hit")
	}
	if !strings.Contains(hits[0].Text, "needle") {
		t.Errorf("hit text = %q, want it to contain needle", hits[0].Text)
	}
}

func TestSourceRejectsPathEscape(t *testing.T) {
	t.Chdir(writeWorkspace(t))
	ctx := context.Background()
	if _, err := New().ReadFile(ctx, "../../../etc/passwd"); err == nil {
		t.Error("ReadFile should reject a path escaping the workspace root")
	}
}

// Under prepared authority an edit reaches disk only through
// PrepareMutation and ApplyPreparedMutation: the direct entry points, on the
// plane and on a service scope, refuse and leave the file as it was.
func TestEditsAreRefusedDirectlyUnderPreparedAuthority(t *testing.T) {
	t.Chdir(writeWorkspace(t))
	ctx := context.Background()
	p := New()
	t.Cleanup(func() { _ = p.Close() })
	if err := p.WriteFile(ctx, fixtureFile, []byte("hi there")); err != nil {
		t.Fatal(err)
	}
	if err := p.ConfigureMutationAuthority(ctx, AuthorityConfig{Mode: AuthorityPrepared}); err != nil {
		t.Fatal(err)
	}
	edit := Edit{Path: fixtureFile, OldText: "hi", NewText: "bye"}
	const refusal = "edit requires preparation under prepared authority"

	scopeDir := t.TempDir()
	scope := ServiceScopeAt("api", scopeDir).(*serviceScope)
	if err := os.WriteFile(filepath.Join(scopeDir, "a.txt"), []byte("hi there"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scope.plane.ConfigureMutationAuthority(ctx, AuthorityConfig{Mode: AuthorityPrepared}); err != nil {
		t.Fatal(err)
	}
	scopeEdit := Edit{Path: "a.txt", OldText: "hi", NewText: "bye"}

	for name, direct := range map[string]func() error{
		"plane ApplyEdit":       func() error { return p.ApplyEdit(ctx, edit) },
		"plane BatchApplyEdits": func() error { return p.BatchApplyEdits(ctx, []Edit{edit}) },
		"scope ApplyEdit":       func() error { return scope.ApplyEdit(ctx, scopeEdit) },
		"scope BatchApplyEdits": func() error { return scope.BatchApplyEdits(ctx, []Edit{scopeEdit}) },
	} {
		if err := direct(); err == nil || !strings.Contains(err.Error(), refusal) {
			t.Errorf("%s under prepared authority = %v, want the preparation refusal", name, err)
		}
	}
	if data, _ := p.ReadFile(ctx, fixtureFile); string(data) != "hi there" {
		t.Fatalf("a refused edit changed the file: %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(scopeDir, "a.txt")); string(data) != "hi there" {
		t.Fatalf("a refused scope edit changed the file: %q", data)
	}

	prepared, err := p.PrepareMutation(ctx, Mutation{Kind: MutationFile, Payload: edit})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.ApplyPreparedMutation(ctx, prepared); err != nil {
		t.Fatalf("the prepared edit must apply: %v", err)
	}
	if data, _ := p.ReadFile(ctx, fixtureFile); string(data) != "bye there" {
		t.Fatalf("after the prepared edit = %q, want %q", data, "bye there")
	}
}
