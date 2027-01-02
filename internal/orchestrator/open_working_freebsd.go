package orchestrator

import (
	"os"

	"golang.org/x/sys/unix"
)

func openWorkingFile(path string) (workingFileIdentity, error) {
	// O_PATH is defined by FreeBSD's fcntl.h but absent from x/sys.
	const oPath = 0x00400000
	return os.OpenFile(path, oPath|unix.O_NOFOLLOW, 0)
}
