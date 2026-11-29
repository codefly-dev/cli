//go:build linux

package atomicdir

import (
	"os"

	"golang.org/x/sys/unix"
)

// ExchangeAt atomically swaps the entries under their opened parent directories.
func ExchangeAt(leftParent *os.File, left string, rightParent *os.File, right string) error {
	return unix.Renameat2(int(leftParent.Fd()), left, int(rightParent.Fd()), right, unix.RENAME_EXCHANGE)
}
