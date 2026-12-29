//go:build unix

package artifact

import (
	"os"
	"syscall"
)

// openArtifactReadOnly opens path without following a final-component symlink
// and without blocking on a FIFO or device node.
func openArtifactReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
