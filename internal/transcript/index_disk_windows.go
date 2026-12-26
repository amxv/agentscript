package transcript

import (
	"errors"
	"io/fs"
	"syscall"
)

const errSharingViolation syscall.Errno = 32

// tryLockFile opens a file that no other process may open at the same time.
func tryLockFile(path string) (release func(), busy bool, err error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, false, err
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, errors.Is(err, errSharingViolation), err
	}
	return func() { _ = syscall.CloseHandle(handle) }, false, nil
}

func fileDiskBytes(info fs.FileInfo) int64 { return diskBytes(info.Size()) }
