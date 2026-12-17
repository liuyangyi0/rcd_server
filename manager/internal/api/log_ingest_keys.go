package api

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Only a nil *LogIngestKeys permits unsigned batches. Loading an explicitly
// configured file must fail closed without disabling OPC or the manager UI.
type LogIngestKeys struct {
	bySource map[string][]byte
}

func LoadLogIngestKeys(path string) (*LogIngestKeys, error) {
	blocked := &LogIngestKeys{}
	file, err := os.Open(path)
	if err != nil {
		return blocked, errors.New("cannot open log sender keys")
	}
	defer file.Close()
	keys := map[string][]byte{}
	rows := bufio.NewScanner(file)
	for line := 1; rows.Scan(); line++ {
		row := strings.TrimSpace(rows.Text())
		if row == "" || strings.HasPrefix(row, "#") {
			continue
		}
		id, encoded, ok := strings.Cut(row, "=")
		id = strings.TrimSpace(id)
		key, err := hex.DecodeString(strings.TrimSpace(encoded))
		if !ok || id == "" || len(id) > 128 || err != nil || len(key) != sha256.Size || keys[id] != nil {
			return blocked, fmt.Errorf("invalid log sender key entry at line %d", line)
		}
		keys[id] = key
	}
	if rows.Err() != nil || len(keys) == 0 {
		return blocked, errors.New("empty or unreadable log sender keys")
	}
	return &LogIngestKeys{bySource: keys}, nil
}

func (keys *LogIngestKeys) acceptsHeaders(header http.Header, now time.Time) bool {
	stamps, signatures := header.Values("X-RCD-Log-Time"), header.Values("X-RCD-Log-Signature")
	if len(keys.bySource) == 0 || len(stamps) != 1 || len(signatures) != 1 || len(signatures[0]) != sha256.Size*2 {
		return false
	}
	sent, err := strconv.ParseInt(stamps[0], 10, 64)
	return err == nil && sent >= now.Unix()-300 && sent <= now.Unix()+300
}

func (keys *LogIngestKeys) verify(header http.Header, source string, digest []byte, now time.Time) bool {
	key, found := keys.bySource[source]
	if !found || !keys.acceptsHeaders(header, now) {
		return false
	}
	got, err := hex.DecodeString(header.Get("X-RCD-Log-Signature"))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("rcd-log-v1\n" + header.Get("X-RCD-Log-Time") + "\n"))
	mac.Write(digest)
	return hmac.Equal(mac.Sum(nil), got)
}
