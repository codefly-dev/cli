//go:build unix

package testhome

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// This test binary imports the package, so its own init has already run: the
// process is the first case.
func TestTheTestBinaryRunsInAHomeOfItsOwn(t *testing.T) {
	dir := os.Getenv(Isolated)
	if dir == "" {
		t.Fatal("the environment is not marked isolated")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if home != filepath.Join(dir, "home") {
		t.Fatalf("home = %s, want it under %s", home, dir)
	}
	if got := filepath.Clean(os.TempDir()); got != filepath.Join(dir, "tmp") {
		t.Fatalf("temporary directory = %s, want it under %s", got, dir)
	}
	// t.TempDir follows TMPDIR: what a test creates there is under the same root.
	if !strings.HasPrefix(t.TempDir(), dir+string(filepath.Separator)) {
		t.Fatal("t.TempDir left the isolated directory")
	}
	for _, name := range []string{"CODEFLY_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		if value, set := os.LookupEnv(name); set {
			t.Errorf("%s = %q survived; it would lead back out of the isolated home", name, value)
		}
	}
	// A socket path holds about a hundred bytes; leave the agents most of them.
	if len(os.TempDir()) > 48 {
		t.Errorf("temporary directory %s is %d bytes long, too long to hold agent sockets", os.TempDir(), len(os.TempDir()))
	}
}

// The tests build peers and helper binaries, so the go command they start must
// resolve the caches it resolved before HOME moved.
func TestTheGoCommandKeepsItsCaches(t *testing.T) {
	output, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Skipf("no go command to ask: %v", err)
	}
	for _, path := range strings.Fields(string(output)) {
		if strings.HasPrefix(path, os.Getenv(Isolated)) {
			t.Errorf("the go command resolved %s inside the isolated home; every build would start cold", path)
		}
	}
}

func TestIsolateMovesHomeAndPinsTheCaches(t *testing.T) {
	realHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realHome, ".docker"), 0o700); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{
		"HOME":         realHome,
		"CODEFLY_HOME": filepath.Join(realHome, "codefly"),
		"GOPATH":       "/chosen/gopath",
	}
	dir := filepath.Join(t.TempDir(), "run")
	err := isolate(dir, realHome,
		func(name string) string { return environment[name] },
		func(name, value string) { environment[name] = value },
		func(name string) { delete(environment, name) })
	if err != nil {
		t.Fatal(err)
	}

	if environment["HOME"] != filepath.Join(dir, "home") || environment["TMPDIR"] != filepath.Join(dir, "tmp") {
		t.Fatalf("HOME and TMPDIR were not moved under %s: %v", dir, environment)
	}
	if _, kept := environment["CODEFLY_HOME"]; kept {
		t.Error("CODEFLY_HOME still names the real home")
	}
	// A value the caller set wins; an unset one is pinned to its old default.
	if environment["GOPATH"] != "/chosen/gopath" {
		t.Errorf("GOPATH = %s, want the caller's own", environment["GOPATH"])
	}
	if got := environment["GOMODCACHE"]; got != "/chosen/gopath/pkg/mod" {
		t.Errorf("GOMODCACHE = %s, want it derived from the caller's GOPATH", got)
	}
	if !strings.HasPrefix(environment["GOCACHE"], realHome) || !strings.HasPrefix(environment["GOENV"], realHome) {
		t.Errorf("GOCACHE and GOENV must stay under the real home: %v", environment)
	}
	if environment["DOCKER_CONFIG"] != filepath.Join(realHome, ".docker") {
		t.Errorf("DOCKER_CONFIG = %q, want the real client configuration", environment["DOCKER_CONFIG"])
	}
}

// `go env -w GOMODCACHE=...` is a setting the environment would override, so a
// default computed here must not be exported over it.
func TestIsolateDoesNotShadowWrittenGoSettings(t *testing.T) {
	realHome := t.TempDir()
	goenv := filepath.Join(realHome, "goenv")
	if err := os.WriteFile(goenv, []byte("GOMODCACHE=/written/modcache\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{"GOENV": goenv}
	pins := pinned(realHome, func(name string) string { return environment[name] })
	if value, exported := pins["GOMODCACHE"]; exported {
		t.Fatalf("GOMODCACHE=%s would shadow the written setting", value)
	}
	if _, exported := pins["GOENV"]; exported {
		t.Fatal("GOENV was already set and must be left alone")
	}
}

func TestOnlyDirectoriesOfDeadRunsOfThisPackageAreRemoved(t *testing.T) {
	root := t.TempDir()
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Skipf("cannot produce an exited process: %v", err)
	}
	abandoned := filepath.Join(root, "pkg-"+strconv.Itoa(dead.Process.Pid))
	live := filepath.Join(root, "pkg-"+strconv.Itoa(os.Getpid()))
	other := filepath.Join(root, "other-"+strconv.Itoa(dead.Process.Pid))
	readOnly := filepath.Join(abandoned, "modcache", "module@v1")
	for _, dir := range []string{readOnly, live, other} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}

	removeAbandoned(root, "pkg-")

	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Errorf("the dead run's directory was kept: %v", err)
	}
	for _, kept := range []string{live, other} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s belongs to a live run or another package and was removed: %v", kept, err)
		}
	}
}
