//go:build !linux

package reviewer

import "errors"

func terminateNative(group int, uid *uint32) error { return nil }
func TerminateContainerNative() error              { return nil }
func VerifyContainerNativeTerminated() error {
	return errors.New("completion requires Linux container termination proof")
}
