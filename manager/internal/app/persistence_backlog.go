package app

import "strings"

// Each component owns its budget under its own state lock. The byte limit
// covers retained variable-size data; the count also bounds struct, channel
// and index overhead. A writer keeps its reservation until SQLite succeeds.
const (
	persistenceMaxRecords = 4096
	persistenceMaxBytes   = 8 << 20
	persistenceBatchSize  = 256
	persistenceErrorBytes = 512
)

type persistenceBacklog struct {
	bytes   int
	dropped uint64
}

func (b *persistenceBacklog) admit(count, size int) bool {
	if count >= persistenceMaxRecords || size > persistenceMaxBytes-b.bytes {
		b.dropped++
		return false
	}
	b.bytes += size
	return true
}

func persistenceFailure(err error) string {
	message := err.Error()
	if message == "" {
		return "persistence failed"
	}
	if len(message) > persistenceErrorBytes {
		message = strings.ToValidUTF8(message[:persistenceErrorBytes-3], "") + "..."
	}
	return strings.Clone(message)
}
