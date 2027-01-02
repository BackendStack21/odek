//go:build !unix

package artifact

import "os"

func openArtifactReadOnly(path string) (*os.File, error) {
	return os.Open(path)
}

func openArtifactInRoot(root *os.Root, rel string) (*os.File, error) {
	return root.Open(rel)
}
