//go:build windows

package ingest

// On Windows, conservatively avoid deleting PID-tagged temp files belonging to other processes
// unless they are cleaned up by the owning process.
func isProcessAlive(pid int) bool {
	return pid > 0
}
