package orchestrator

import (
	"os"

	"golang.org/x/sys/unix"
)

func openWorkingFile(path string) (workingFileIdentity, error) {
	return os.OpenFile(path, unix.O_PATH|unix.O_NOFOLLOW, 0)
}
