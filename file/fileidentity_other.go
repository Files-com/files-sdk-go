//go:build !windows && !darwin

package file

import "os"

// volumeKeepsFileIDs reports true, so other platforms keep refusing a file
// whose ID differs.
func volumeKeepsFileIDs(*os.File) bool {
	return true
}
