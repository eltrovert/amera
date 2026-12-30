package store

import (
	"crypto/sha256"
	"encoding/hex"
)

// ContentHash is memories.content_hash. Pass the values as stored, after scrubbing.
func ContentHash(project, title, narrative string) string {
	sum := sha256.Sum256([]byte(project + "\n" + title + "\n" + narrative))
	return hex.EncodeToString(sum[:])
}
