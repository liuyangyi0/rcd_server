//go:build !windows

package storage

import (
	"math"
	"testing"
)

func TestClampDiskFree(t *testing.T) {
	if got := clampDiskFree(0, 4096); got != 0 {
		t.Fatalf("clampDiskFree(0, 4096) = %d, want 0", got)
	}
	if got := clampDiskFree(10, 4096); got != 40960 {
		t.Fatalf("clampDiskFree(10, 4096) = %d, want 40960", got)
	}
	if got := clampDiskFree(math.MaxUint64, 4096); got != math.MaxInt64 {
		t.Fatalf("clampDiskFree(MaxUint64, 4096) = %d, want MaxInt64", got)
	}
}
