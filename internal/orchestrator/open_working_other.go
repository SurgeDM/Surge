//go:build !linux && !darwin && !freebsd && !windows

package orchestrator

func openWorkingFile(path string) (workingFileIdentity, error) {
	return linkWorkingFile(path)
}
