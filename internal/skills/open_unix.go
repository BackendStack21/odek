//go:build unix

package skills

import (
	"os"
	"syscall"
)

func openSkillReadOnly(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
