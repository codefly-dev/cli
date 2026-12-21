package solutionrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/sourcestats"
)

// SourceStatistics measures a resolved source tree. Use
// the same Git selection as frontend builds, including new local sources.
// The caller verifies that the root is a source tree before counting.
func SourceStatistics(ctx context.Context, dir string) (*sourcestats.Stats, error) {
	var selected map[string]bool
	if frontendRepository(dir) != "" {
		names, err := listFiles(ctx, dir, true, true)
		if err != nil {
			return nil, err
		}
		selected = map[string]bool{}
		for name, tracked := range names {
			if !filepath.IsLocal(name) {
				return nil, fmt.Errorf("unexpected source path %q", name)
			}
			// A sparse checkout can have a clean status while omitting
			// tracked files that the filesystem walk would silently miss.
			if tracked {
				if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
					return nil, fmt.Errorf("incomplete source checkout at %s: %w", name, err)
				}
			}
			for path := filepath.ToSlash(name); path != "."; path = filepath.ToSlash(filepath.Dir(path)) {
				if selected[path] {
					break
				}
				selected[path] = true
			}
		}
	}
	// API exports include copies of the same service proto under every
	// endpoint. They are generator output, not additional implementation.
	exports := filepath.ToSlash(filepath.Dir(composition.APIContractCatalogFileName)) + "/"
	return sourcestats.Count(os.DirFS(dir), sourcestats.Options{
		Generated: func(name string) bool { return strings.HasPrefix(name, exports) },
		Skip: func(name string, isDir bool) bool {
			if selected != nil && !selected[name] {
				return true
			}
			if !isDir {
				return false
			}
			switch filepath.Base(name) {
			case ".codefly", ".next", ".turbo", ".local", ".cache", "coverage":
				return true
			}
			return false
		}})
}

// StatisticsFile is included in the contract tree shipped with a module.
const StatisticsFile = "contracts/source-stats.codefly.json"

type releaseSize struct {
	Package string             `json:"package"`
	Version string             `json:"version"`
	Stats   *sourcestats.Stats `json:"source_stats"`
}

// ReleaseStatistics computes the bytes while the publisher still has source.
func ReleaseStatistics(ctx context.Context, dir, id, version string) ([]byte, error) {
	stats, err := SourceStatistics(ctx, dir)
	if err != nil {
		return nil, err
	}
	return json.Marshal(releaseSize{Package: id, Version: version, Stats: stats})
}

// ReleasedStatistics only reads verified package contents. It returns nil
// for older packages without measurements. It never counts the API stubs.
func ReleasedStatistics(dir, id, version string) (*sourcestats.Stats, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := root.ReadFile(StatisticsFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v releaseSize
	if err = json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	if v.Package != id || v.Version != version {
		return nil, fmt.Errorf("source statistics for %s@%s do not match %s@%s", v.Package, v.Version, id, version)
	}
	if err = v.Stats.Validate(); err != nil {
		return nil, err
	}
	// The publisher emits canonical JSON. This also detects absent fields,
	// duplicate keys and null counts that JSON decoding would treat as zero.
	encoded, err := json.Marshal(v)
	if err != nil || !bytes.Equal(encoded, bytes.TrimSpace(raw)) {
		return nil, fmt.Errorf("noncanonical release source statistics")
	}
	return v.Stats, nil
}
