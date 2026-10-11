//go:build !linux

package githubcli

import "os"

func allocateStorageProbe(f *os.File) error {
	_, err := f.Write(make([]byte, 64<<10))
	return err
}
