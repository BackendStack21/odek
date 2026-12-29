//go:build !unix

package skills

import "os"

func openSkillReadOnly(path string) (*os.File, error) {
	return os.Open(path)
}
