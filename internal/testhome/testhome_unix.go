//go:build unix

package testhome

import (
	"hash/fnv"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

func init() {
	if _, marked := syscall.Getenv(Isolated); marked {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	dir, err := ownDirectory()
	if err == nil {
		err = isolate(dir, home, os.Getenv, setenv, unsetenv)
	}
	if err != nil {
		// Running on with the developer's home is the one thing this package
		// exists to prevent, so there is no fallback.
		panic("testhome: cannot isolate the test binary's home: " + err.Error())
	}
	setenv(Isolated, dir)
}

func setenv(name, value string) { _ = os.Setenv(name, value) }
func unsetenv(name string)      { _ = os.Unsetenv(name) }

// ownDirectory is the directory of this process, after removing what earlier
// runs of the same package left behind.
func ownDirectory() (string, error) {
	root, err := sharedRoot()
	if err != nil {
		return "", err
	}
	working, err := os.Getwd()
	if err != nil {
		return "", err
	}
	// One directory per package directory and process. `go test` runs a test
	// binary in its package's directory, so the prefix names the package of
	// this checkout, and what an earlier run of it left behind can be told
	// from what another package is using right now.
	prefix := packagePrefix(working)
	removeAbandoned(root, prefix)
	return filepath.Join(root, prefix+strconv.Itoa(os.Getpid())), nil
}

// isolate creates the home and the temporary directory under dir and points
// the environment at them. It takes the environment as functions so the test
// of this package can run it without touching its own.
func isolate(dir, home string, getenv func(string) string, set func(name, value string), unset func(string)) error {
	for _, sub := range []string{"home", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return err
		}
	}

	// Pin what must keep pointing at the real machine before HOME moves:
	// each of these defaults to a path under HOME or an XDG directory.
	for name, value := range pinned(home, getenv) {
		set(name, value)
	}
	for _, name := range []string{"CODEFLY_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		unset(name)
	}
	set("HOME", filepath.Join(dir, "home"))
	set("TMPDIR", filepath.Join(dir, "tmp"))
	return nil
}

// sharedRoot is the directory every isolated test binary of this user works
// under. It is short on purpose: agents listen on Unix sockets under TMPDIR,
// and a socket path is limited to about a hundred bytes, which macOS's own
// per-user temporary directory already uses half of.
func sharedRoot() (string, error) {
	base := "/tmp"
	if info, err := os.Stat(base); err != nil || !info.IsDir() {
		base = os.TempDir()
	}
	root := filepath.Join(base, "codefly-test-"+strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	// /tmp is shared: refuse a directory someone else prepared under our name.
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !info.IsDir() || !ok || int(stat.Uid) != os.Getuid() {
		return "", &os.PathError{Op: "testhome", Path: root, Err: syscall.EPERM}
	}
	return root, nil
}

func packagePrefix(working string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(working))
	return strconv.FormatUint(uint64(hash.Sum32()), 36) + "-"
}

// removeAbandoned removes the directories earlier runs of this package left:
// those whose process is gone. A test binary has no hook that runs after its
// last test, so each run clears up after the one before it.
func removeAbandoned(root, prefix string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		rest, mine := strings.CutPrefix(entry.Name(), prefix)
		if !mine {
			continue
		}
		pid, err := strconv.Atoi(rest)
		if err != nil || pid <= 1 || processExists(pid) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		// The module cache writes read-only directories; a test that built
		// with a GOMODCACHE of its own leaves some behind.
		_ = filepath.WalkDir(path, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700) //nolint:gosec // G302: a directory this user's own test run created, about to be removed
			}
			return nil
		})
		_ = os.RemoveAll(path)
	}
}

func processExists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// pinned is what keeps pointing at the real machine, as NAME -> value. A
// variable already set is the caller's choice and is left alone.
func pinned(home string, getenv func(string) string) map[string]string {
	pins := map[string]string{}
	if home == "" {
		return pins
	}
	goenv := getenv("GOENV")
	if goenv == "" {
		goenv = filepath.Join(userConfigDir(home, getenv), "go", "env")
		pins["GOENV"] = goenv
	}
	// `go env -w` settings lose to the environment, so a default computed
	// here must not shadow one of them.
	written := goEnvFile(goenv)
	choose := func(name, fallback string) string {
		if value := getenv(name); value != "" {
			return value
		}
		if value := written[name]; value != "" {
			return value
		}
		pins[name] = fallback
		return fallback
	}
	choose("GOCACHE", filepath.Join(userCacheDir(home, getenv), "go-build"))
	gopath := choose("GOPATH", filepath.Join(home, "go"))
	choose("GOMODCACHE", filepath.Join(filepath.SplitList(gopath)[0], "pkg", "mod"))

	for name, directory := range map[string]string{
		"DOCKER_CONFIG":    filepath.Join(home, ".docker"),
		"npm_config_cache": filepath.Join(home, ".npm"),
	} {
		if getenv(name) != "" {
			continue
		}
		if info, err := os.Stat(directory); err == nil && info.IsDir() {
			pins[name] = directory
		}
	}
	return pins
}

func userCacheDir(home string, getenv func(string) string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Caches")
	}
	if dir := getenv("XDG_CACHE_HOME"); filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(home, ".cache")
}

func userConfigDir(home string, getenv func(string) string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support")
	}
	if dir := getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(home, ".config")
}

// goEnvFile reads the NAME=value lines `go env -w` writes.
func goEnvFile(path string) map[string]string {
	written := map[string]string{}
	data, err := os.ReadFile(path) //nolint:gosec // G304: the user's own Go settings file
	if err != nil {
		return written
	}
	for _, line := range strings.Split(string(data), "\n") {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			written[name] = value
		}
	}
	return written
}
