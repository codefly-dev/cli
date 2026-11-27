package generate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/codefly-dev/cli/internal/atomicdir"
	runcomposition "github.com/codefly-dev/cli/pkg/composition"
	"github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/shared"
)

// Generate and validate a complete export without writing into any live endpoint.
// The staged layout matches the module so the ordinary package validator reads
// the exact bytes about to be published, including their canonical relative paths.
func publishContractTree(ctx context.Context, module *resources.Module, opts generateOptions, generate func(generateOptions) (*composition.APIContractCatalog, error)) (*composition.APIContractCatalog, error) {
	root, err := filepath.EvalSymlinks(module.Dir())
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(module.Dir(), opts.writeDir)
	if err != nil {
		return nil, err
	}
	external := !filepath.IsLocal(relative)
	if external {
		relative = "output"
	}
	staged, err := os.MkdirTemp(root, ".codefly-contracts-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(staged) }()
	stage := opts
	stage.stagedModule = staged
	stage.writeDir = filepath.Join(staged, relative)
	lock := filepath.Join(resources.CodeflyHomeDir(), "locks", fmt.Sprintf("%x.contracts.lock", sha256.Sum256([]byte(root))))
	var catalog *composition.APIContractCatalog
	err = runcomposition.WithFileLockContext(ctx, lock, 10*time.Minute, func() error {
		// A package may declare the output as its artifact-root before the
		// first generation. Its manifest loader checks that root exists.
		if mkdirErr := os.MkdirAll(opts.writeDir, 0o755); mkdirErr != nil {
			return mkdirErr
		}
		var generateErr error
		catalog, generateErr = generate(stage)
		if generateErr != nil {
			return generateErr
		}
		// Only these paths are owned. --output may share a directory with other
		// commands; never replace that directory or copy its unrelated contents.
		var paths []string
		for i := range catalog.Endpoints {
			endpoint := &catalog.Endpoints[i]
			paths = append(paths, filepath.Join(relative, endpoint.Service, endpoint.Endpoint))
		}
		paths = append(paths, filepath.Join(relative, "catalog.codefly.json"))
		_, statErr := os.Stat(filepath.Join(staged, composition.PackageManifestFileName))
		switch {
		case statErr == nil:
			paths = append(paths, composition.PackageManifestFileName)
		case !errors.Is(statErr, os.ErrNotExist):
			return statErr
		}
		if external {
			// External catalogs can describe modules without exported endpoints.
			// Catalog validation rejects endpoint paths outside the module.
			if len(catalog.Endpoints) != 0 {
				return fmt.Errorf("cannot publish external contract paths for module %s", module.Name)
			}
			bytes, readErr := os.ReadFile(filepath.Join(stage.writeDir, "catalog.codefly.json"))
			if readErr != nil {
				return readErr
			}
			if writeErr := shared.WriteFileAtomic(ctx, filepath.Join(opts.writeDir, "catalog.codefly.json"), bytes, 0o644); writeErr != nil {
				return writeErr
			}
			paths = paths[1:]
		}
		return publishContractPaths(ctx, root, staged, paths)
	})
	return catalog, err
}

type publishedContract struct {
	path     string
	replaced bool
}

// The old tree stays under its staging name until the catalog and manifest have
// been published. If a later promotion fails, each completed move is reversible.
func publishContractPaths(ctx context.Context, root, staged string, paths []string) (err error) {
	var published []publishedContract
	defer func() {
		if err == nil {
			return
		}
		for i := len(published) - 1; i >= 0; i-- {
			change := published[i]
			live := filepath.Join(root, change.path)
			candidate := filepath.Join(staged, change.path)
			if change.replaced {
				err = errors.Join(err, exchangeContractPaths(candidate, live))
			} else {
				err = errors.Join(err, os.Rename(live, candidate))
			}
		}
	}()
	for _, name := range paths {
		if err = ctx.Err(); err != nil {
			return err
		}
		live := filepath.Join(root, name)
		candidate := filepath.Join(staged, name)
		if err = os.MkdirAll(filepath.Dir(live), 0o755); err != nil {
			return err
		}
		_, statErr := os.Lstat(live)
		replaced := statErr == nil
		switch {
		case replaced:
			err = exchangeContractPaths(candidate, live)
		case errors.Is(statErr, os.ErrNotExist):
			err = os.Rename(candidate, live)
		default:
			return statErr
		}
		if err != nil {
			return fmt.Errorf("publish %s: %w", name, err)
		}
		published = append(published, publishedContract{name, replaced})
	}
	return nil
}

func exchangeContractPaths(staged, live string) error {
	source, err := os.Open(filepath.Dir(staged))
	if err != nil {
		return err
	}
	defer source.Close()
	destination, err := os.Open(filepath.Dir(live))
	if err != nil {
		return err
	}
	defer destination.Close()
	return atomicdir.ExchangeAt(source, filepath.Base(staged), destination, filepath.Base(live))
}
