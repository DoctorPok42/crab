package main

import (
	"bytes"
	"testing"
)

// Expected values come from CrabS3's own computeFileHash (lib/file-hash.ts) on the same bytes.
func TestContentHashMatchesCrabS3(t *testing.T) {
	cases := map[int]string{
		0:                    "5df6e0e2761359d30a8275058e299fcc0381534545f55cf43e41983f5d4c9456",
		5:                    "768a07c1dee8e668bcf5982658abf8ee1fdaa6378c342192a51dcfae2a672ac3",
		hashBlockSize:        "94053148ce49dfe4557d979339af39e890b292fd7075c4888b4c4f10ab8c2694",
		hashBlockSize + 1000: "2140d805229f8e143ec8c83b6c817ef48d806c10a10738bb9f7527aba6b9f105",
	}
	for size, want := range cases {
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = byte(i % 251)
		}
		got, err := contentHash(bytes.NewReader(buf))
		if err != nil || got != want {
			t.Errorf("size %d: got %s, %v; want %s", size, got, err, want)
		}
	}
}
