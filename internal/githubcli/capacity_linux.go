package githubcli

import (
	"os"
	"syscall"
)

func allocateStorageProbe(f *os.File) error {
	// Reserve real blocks rather than writing into the last blocks while Git
	// is still exiting. Failed tmpfs allocation rolls back its partial range.
	return syscall.Fallocate(int(f.Fd()), 0, 0, 64<<10)
}
