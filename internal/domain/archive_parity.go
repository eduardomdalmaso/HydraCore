package domain

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const parityHeaderBytes = 8

var (
	ErrInvalidParityShardCount = errors.New("parity encoding requires at least 3 disks (2 data + 1 parity)")
	ErrTooManyMissingShards    = errors.New("cannot reconstruct parity segment: more than 1 shard is missing")
)

// EncodeParityShards splits payload across (numDisks-1) equal-sized data shards plus 1 XOR parity shard.
// Each data shard carries a uniform size; shard 0 prefixes an 8-byte uint64 length header so exact
// payload truncation is deterministic even when 1 disk fails completely.
func EncodeParityShards(payload []byte, numDisks int) ([][]byte, error) {
	if numDisks < 3 {
		return nil, ErrInvalidParityShardCount
	}
	dataShards := numDisks - 1

	framedLen := parityHeaderBytes + len(payload)
	shardSize := (framedLen + dataShards - 1) / dataShards
	if shardSize == 0 {
		shardSize = parityHeaderBytes
	}

	framed := make([]byte, shardSize*dataShards)
	binary.BigEndian.PutUint64(framed[:parityHeaderBytes], uint64(len(payload)))
	copy(framed[parityHeaderBytes:], payload)

	shards := make([][]byte, numDisks)
	parity := make([]byte, shardSize)

	for i := 0; i < dataShards; i++ {
		start := i * shardSize
		chunk := make([]byte, shardSize)
		copy(chunk, framed[start:start+shardSize])
		shards[i] = chunk
		xorBytes(parity, chunk)
	}
	shards[numDisks-1] = parity
	return shards, nil
}

// ReconstructMissingShard rebuilds the exact bytes of 1 missing shard (at missingIdx) via XOR of the N-1 surviving shards.
func ReconstructMissingShard(shards [][]byte) (int, []byte, error) {
	if len(shards) < 3 {
		return -1, nil, ErrInvalidParityShardCount
	}
	missingIdx := -1
	shardSize := 0

	for i, sh := range shards {
		if len(sh) == 0 {
			if missingIdx != -1 {
				return -1, nil, ErrTooManyMissingShards
			}
			missingIdx = i
			continue
		}
		if shardSize == 0 {
			shardSize = len(sh)
		} else if len(sh) != shardSize {
			return -1, nil, fmt.Errorf("inconsistent parity shard length: got %d, expected %d", len(sh), shardSize)
		}
	}

	if missingIdx == -1 {
		return -1, nil, nil
	}
	if shardSize == 0 {
		return -1, nil, ErrTooManyMissingShards
	}

	rebuilt := make([]byte, shardSize)
	for i, sh := range shards {
		if i == missingIdx {
			continue
		}
		xorBytes(rebuilt, sh)
	}
	return missingIdx, rebuilt, nil
}

// ReconstructParityPayload reassembles the exact original segment bytes from N shards, tolerating any 1 missing disk.
func ReconstructParityPayload(shards [][]byte) ([]byte, error) {
	if len(shards) < 3 {
		return nil, ErrInvalidParityShardCount
	}

	working := make([][]byte, len(shards))
	copy(working, shards)

	missingIdx, rebuilt, err := ReconstructMissingShard(working)
	if err != nil {
		return nil, err
	}
	if missingIdx >= 0 {
		working[missingIdx] = rebuilt
	}

	dataShards := len(working) - 1
	shardSize := len(working[0])
	if shardSize == 0 {
		return nil, ErrTooManyMissingShards
	}

	framed := make([]byte, 0, dataShards*shardSize)
	for i := 0; i < dataShards; i++ {
		if len(working[i]) != shardSize {
			return nil, fmt.Errorf("corrupted data shard %d size", i)
		}
		framed = append(framed, working[i]...)
	}

	if len(framed) < parityHeaderBytes {
		return nil, fmt.Errorf("reconstructed parity buffer shorter than header")
	}
	origLen := binary.BigEndian.Uint64(framed[:parityHeaderBytes])
	maxPayload := uint64(len(framed) - parityHeaderBytes)
	if origLen > maxPayload {
		return nil, fmt.Errorf("invalid parity header length %d (max %d)", origLen, maxPayload)
	}

	out := make([]byte, origLen)
	copy(out, framed[parityHeaderBytes:parityHeaderBytes+int(origLen)])
	return out, nil
}

func xorBytes(dst, src []byte) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
		dst[i] ^= src[i]
	}
}
