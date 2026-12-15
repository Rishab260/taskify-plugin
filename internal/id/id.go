package id

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"time"
)

var fallbackSeq uint64

// New generates a sortable, unique, CLI-friendly prefixed ID
// formatted as "<prefix>_<unixms_hex><rand_hex>".
func New(prefix string) string {
	ts := time.Now().UTC().UnixMilli()
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		n := atomic.AddUint64(&fallbackSeq, 1)
		return fmt.Sprintf("%s_%012x%08x", prefix, ts, uint32(n))
	}
	return fmt.Sprintf("%s_%012x%s", prefix, ts, hex.EncodeToString(buf[:]))
}
