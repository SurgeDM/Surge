package orchestrator

import (
	"os"

	"golang.org/x/sys/unix"
)

func openWorkingFile(path string) (workingFileIdentity, error) {
	file, err := os.OpenFile(path, unix.O_EVTONLY|unix.O_SYMLINK|unix.O_NONBLOCK, 0)
	if os.IsPermission(err) {
		return linkWorkingFile(path)
	}
	return file, err
}
