//go:build !linux

package manager

import "context"

// There is no verified live-daemon executable identity comparison on this platform.
func daemonExecutableState(_ context.Context) (state, advice string, staged bool) {
	return executableStateUnknown, "", false
}
