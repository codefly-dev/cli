//go:build !darwin && !linux

package atomicdir

import (
	"fmt"
	"os"
)

// ExchangeAt atomically swaps the entries under their opened parent directories.
func ExchangeAt(_ *os.File, _ string, _ *os.File, _ string) error {
	return fmt.Errorf("atomic directory exchange is not supported on this platform")
}
