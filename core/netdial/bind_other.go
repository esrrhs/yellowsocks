//go:build !windows && !darwin

package netdial

import "syscall"

// bindControl is a no-op outside Windows: TUN mode currently ships only for
// Windows, and the other platforms have no IP_UNICAST_IF equivalent wired
// into this helper yet.
func bindControl(index uint32, network string, c syscall.RawConn) error {
	return nil
}

// bindSocketFD is a no-op outside Windows/Darwin; see bindControl.
func bindSocketFD(fd uintptr) error {
	return nil
}

// bindSocketFDFamily is a no-op outside Windows/Darwin; see bindControl.
func bindSocketFDFamily(fd uintptr, index uint32, network string) error {
	return nil
}
