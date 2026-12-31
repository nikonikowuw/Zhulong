//go:build !linux

package algorunner

// waitExitWithoutReap is a no-op on non-Linux platforms; SignalGroup still
// synchronizes against p.reaped once cmd.Wait finishes.
func waitExitWithoutReap(int) {}
