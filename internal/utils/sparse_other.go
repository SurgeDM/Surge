//go:build !windows

package utils

import "os"

// MarkSparse is a no-op: only Windows needs files to be flagged explicitly.
func MarkSparse(*os.File) error {
	return nil
}
