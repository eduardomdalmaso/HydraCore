//go:build !linux

package shm

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	headerSize     = 64
	slotHeaderSize = 64
)

// Writer provides a portable file-backed ring buffer writer on non-Linux platforms (Windows / macOS).
type Writer struct {
	mu         sync.Mutex
	file       *os.File
	filePath   string
	slotCount  uint32
	slotSize   uint32
	maxPayload uint32
	frameSeq   uint64
	notifySeq  uint32
}

// OpenWriter creates or truncates a portable shared ring buffer file on Windows/macOS.
func (m *Manager) OpenWriter(streamID string, slotCount, maxPayloadBytes uint32) (*Writer, error) {
	if slotCount == 0 {
		slotCount = 16
	}
	if maxPayloadBytes == 0 {
		maxPayloadBytes = 512 * 1024
	}
	slotSize := slotHeaderSize + maxPayloadBytes
	totalSize := int64(headerSize) + int64(slotCount)*int64(slotSize)
	filePath := filepath.Join(m.baseDir, fmt.Sprintf("hydra_%s", streamID))

	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0666)
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(totalSize); err != nil {
		_ = f.Close()
		_ = os.Remove(filePath)
		return nil, err
	}

	var hdr [headerSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], HydraMagic)
	binary.LittleEndian.PutUint32(hdr[4:8], HydraVersion)
	binary.LittleEndian.PutUint32(hdr[8:12], 1920)
	binary.LittleEndian.PutUint32(hdr[12:16], 1080)
	binary.LittleEndian.PutUint32(hdr[16:20], 1)
	binary.LittleEndian.PutUint32(hdr[20:24], slotCount)
	binary.LittleEndian.PutUint32(hdr[24:28], slotSize)
	if _, err := f.WriteAt(hdr[:], 0); err != nil {
		_ = f.Close()
		_ = os.Remove(filePath)
		return nil, err
	}

	return &Writer{
		file:       f,
		filePath:   filePath,
		slotCount:  slotCount,
		slotSize:   slotSize,
		maxPayload: maxPayloadBytes,
	}, nil
}

// WriteFrame writes a frame into the next ring slot on Windows/macOS.
func (w *Writer) WriteFrame(timestampUs uint64, isKeyframe bool, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil || len(data) == 0 || uint32(len(data)) > w.maxPayload {
		return nil
	}

	w.frameSeq++
	w.notifySeq++
	seq := w.frameSeq
	slotIdx := uint32(seq % uint64(w.slotCount))
	offset := int64(headerSize) + int64(slotIdx)*int64(w.slotSize)

	var flags uint32
	if isKeyframe {
		flags = 1
	}

	var slotHdr [slotHeaderSize]byte
	binary.LittleEndian.PutUint64(slotHdr[0:8], seq)
	binary.LittleEndian.PutUint64(slotHdr[8:16], timestampUs)
	binary.LittleEndian.PutUint64(slotHdr[16:24], seq)
	binary.LittleEndian.PutUint32(slotHdr[24:28], uint32(len(data)))
	binary.LittleEndian.PutUint32(slotHdr[28:32], flags)

	_, _ = w.file.WriteAt(slotHdr[:], offset)
	_, _ = w.file.WriteAt(data, offset+slotHeaderSize)

	var seqUpdate [12]byte
	binary.LittleEndian.PutUint32(seqUpdate[0:4], w.notifySeq)
	binary.LittleEndian.PutUint64(seqUpdate[4:12], seq)
	_, _ = w.file.WriteAt(seqUpdate[:], 28)
	return nil
}

// Close closes and removes the ring buffer file.
func (w *Writer) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	if w.filePath != "" {
		_ = os.Remove(w.filePath)
		w.filePath = ""
	}
}
