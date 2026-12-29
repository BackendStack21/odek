//go:build !unix

package artifact

import "os"

func openArtifactReadOnly(path string) (*os.File, error) {
	return os.Open(path)
}
