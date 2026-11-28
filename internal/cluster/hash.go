package cluster

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
)

// Buckets is the fixed number of write buckets; a repository's bucket is the
// first byte of its repository ID (hex SHA-256 of the name) and never changes.
const Buckets = 256

// BucketOf returns the bucket of a repository ID; -1 for a malformed ID.
func BucketOf(repoID string) int {
	if len(repoID) < 2 {
		return -1
	}
	var b int
	if _, err := fmt.Sscanf(repoID[:2], "%02x", &b); err != nil {
		return -1
	}
	return b
}

func BucketID(b int) string { return fmt.Sprintf("%02x", b) }

// rendezvous orders candidates by highest-random-weight for a key. All
// instances compute the same order from the same member list.
func rendezvous(key string, candidates []string) []string {
	type scored struct {
		id    string
		score uint64
	}
	s := make([]scored, 0, len(candidates))
	for _, id := range candidates {
		h := sha256.Sum256([]byte(id + "\x00" + key))
		s = append(s, scored{id, binary.BigEndian.Uint64(h[:8])})
	}
	sort.Slice(s, func(i, j int) bool {
		if s[i].score != s[j].score {
			return s[i].score > s[j].score
		}
		return s[i].id < s[j].id
	})
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = v.id
	}
	return out
}
