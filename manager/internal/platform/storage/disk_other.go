//go:build !windows

package storage

import (
	"math"
	"math/bits"

	"golang.org/x/sys/unix"
)

func DiskFree(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 || stat.Bavail <= 0 {
		return 0, nil
	}
	return clampDiskFree(uint64(stat.Bavail), uint64(stat.Bsize)), nil
}

func clampDiskFree(avail, blockSize uint64) int64 {
	hi, lo := bits.Mul64(avail, blockSize)
	if hi != 0 || lo > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(lo)
}
