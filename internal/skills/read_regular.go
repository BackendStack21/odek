package skills

import (
	"errors"
	"io"
)

var errSkillFileInvalid = errors.New("skill file is not a bounded regular file")

// readSkillFileRegular opens path without following symlinks or blocking on
// FIFOs/devices, verifies the open descriptor is a regular file within
// MaxSkillFileBytes, and reads its contents with a hard byte bound.
func readSkillFileRegular(path string) ([]byte, error) {
	f, err := openSkillReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxSkillFileBytes {
		return nil, errSkillFileInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSkillFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > MaxSkillFileBytes {
		return nil, errSkillFileInvalid
	}
	return data, nil
}
