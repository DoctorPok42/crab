package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
)

const hashBlockSize = 64 << 20 // must match HASH_CHUNK_SIZE in CrabS3/lib/file-hash.ts

// contentHash is CrabS3's dedupe hash: SHA-256 of the concatenated SHA-256 of each 64 MiB block.
// It is not sha256sum. An empty input still counts as one (empty) block, like the web UI.
func contentHash(r io.Reader) (string, error) {
	outer := sha256.New()
	buf := make([]byte, 1<<20)
	for first := true; ; first = false {
		inner := sha256.New()
		n, err := io.CopyBuffer(inner, io.LimitReader(r, hashBlockSize), buf)
		if err != nil {
			return "", err
		}
		if n == 0 && !first {
			break
		}
		outer.Write(inner.Sum(nil))
		if n < hashBlockSize {
			break
		}
	}
	return hex.EncodeToString(outer.Sum(nil)), nil
}
