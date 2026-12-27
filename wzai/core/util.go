package core

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"time"
)

func toString(v any) string { return fmt.Sprint(v) }

// ToString renders any config id value as a string (exported counterpart of
// toString for plugins that iterate owners/admins).
func ToString(v any) string { return toString(v) }

// RandomInt returns a cryptographically secure random int in [min, max].
func RandomInt(min, max int) int {
	if max <= min {
		return min
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max-min+1)))
	if err != nil {
		return min
	}
	return min + int(n.Int64())
}

// SHA256Hex hashes the string with SHA-256.
func SHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func Sleep(d time.Duration) { time.Sleep(d) }
