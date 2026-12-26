//go:build !windows

package transcript

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// tryLockFile takes an exclusive lock that every agentscript process shares.
func tryLockFile(path string) (release func(), busy bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR), err
	}
	return func() { _ = f.Close() }, false, nil
}

// fileDiskBytes is what a file takes on disk. Some file systems report blocks
// only once they are flushed, so it is never less than the rounded length.
func fileDiskBytes(info fs.FileInfo) int64 {
	size := diskBytes(info.Size())
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		size = max(size, int64(stat.Blocks)*512)
	}
	return size
}
