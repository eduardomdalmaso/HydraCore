package recorder

import (
	"bytes"
	"fmt"
	"sync"
	"time"

	"hydrastream/internal/domain"
)

// FlushedBulkSegment holds a coalesced bulk video buffer and its indexed 1s-5s micro-fragments.
type FlushedBulkSegment struct {
	Fragment *domain.RecordingFragment
	Data     []byte
}

type preBufferChunk struct {
	span domain.MicroFragmentSpan
	data []byte
}

// BulkSegmentAccumulator coalesces dynamic 1s-5s IDR-aligned micro-fragments in RAM
// and emits sequential bulk flushes (by duration or max bytes) with zero intermediate disk I/O.
type BulkSegmentAccumulator struct {
	mu            sync.Mutex
	tenantID      string
	streamID      string
	codec         string
	recordingMode string
	cfg           domain.BulkSegmentConfig

	buf            bytes.Buffer
	bulkStart      time.Time
	spans          []domain.MicroFragmentSpan
	microOpen      bool
	microStart     time.Time
	microOffset    int64
	microBytes     int64
	microStartsIDR bool

	preRing []preBufferChunk
	seqNum  uint64
}

// NewBulkSegmentAccumulator creates a RAM-backed dynamic micro-fragment accumulator for one stream.
func NewBulkSegmentAccumulator(tenantID, streamID, codec, mode string, cfg domain.BulkSegmentConfig) *BulkSegmentAccumulator {
	if tenantID == "" {
		tenantID = "00000000-0000-0000-0000-000000000001"
	}
	if codec == "" {
		codec = "h264"
	}
	if mode == "" {
		mode = "continuous"
	}
	return &BulkSegmentAccumulator{
		tenantID:      tenantID,
		streamID:      streamID,
		codec:         codec,
		recordingMode: mode,
		cfg:           cfg.Normalize(),
	}
}

// ObserveRTP inspects an RTP packet, detects IDR keyframes, cuts 1s-5s micro-fragments in RAM,
// and returns a coalesced bulk segment whenever BulkFlushDuration or BulkMaxBytes is reached.
func (a *BulkSegmentAccumulator) ObserveRTP(rtp []byte, now time.Time) (*FlushedBulkSegment, bool) {
	payload, ok := ExtractRTPPayload(rtp)
	if !ok || len(payload) == 0 {
		return nil, false
	}
	isIDR := IsRTPKeyframe(rtp, a.codec)
	return a.WriteChunk(payload, isIDR, now)
}

// WriteChunk appends framed media bytes into the active 1s-5s micro-fragment and checks bulk flush rules.
func (a *BulkSegmentAccumulator) WriteChunk(chunk []byte, isIDR bool, now time.Time) (*FlushedBulkSegment, bool) {
	if len(chunk) == 0 {
		return nil, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	var flushed *FlushedBulkSegment

	// Check if existing 1s-5s micro-fragment should close at this packet boundary.
	if a.microOpen && a.microBytes > 0 {
		elapsedMicro := now.Sub(a.microStart)
		if domain.ShouldCutMicroFragment(elapsedMicro, isIDR, a.cfg) {
			a.closeMicroLocked(now)
			if domain.ShouldFlushBulk(now.Sub(a.bulkStart), int64(a.buf.Len()), a.cfg) {
				flushed = a.flushLocked(now)
			}
		}
	}

	if a.buf.Len() == 0 {
		a.bulkStart = now
	}
	if !a.microOpen {
		a.microOpen = true
		a.microStart = now
		a.microOffset = int64(a.buf.Len())
		a.microBytes = 0
		a.microStartsIDR = isIDR
	}

	// Prefix 4-byte Annex-B start code so concatenated NAL payloads remain stream-parseable.
	startCode := [4]byte{0x00, 0x00, 0x00, 0x01}
	_, _ = a.buf.Write(startCode[:])
	_, _ = a.buf.Write(chunk)
	a.microBytes += int64(4 + len(chunk))

	// Hard memory safety valve: flush immediately if BulkMaxBytes is reached mid-GOP.
	if flushed == nil && int64(a.buf.Len()) >= a.cfg.BulkMaxBytes {
		a.closeMicroLocked(now)
		flushed = a.flushLocked(now)
	}

	return flushed, flushed != nil
}

// Flush forces an immediate bulk emission of any buffered micro-fragments (e.g., on stream stop).
func (a *BulkSegmentAccumulator) Flush(now time.Time) (*FlushedBulkSegment, bool) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.buf.Len() == 0 {
		return nil, false
	}
	if a.microOpen && a.microBytes > 0 {
		a.closeMicroLocked(now)
	}
	out := a.flushLocked(now)
	return out, out != nil
}

// PreBufferBytes returns a zero-disk-I/O coalesced copy of the recent 5s RAM pre-event ring buffer.
func (a *BulkSegmentAccumulator) PreBufferBytes() ([]byte, []domain.MicroFragmentSpan) {
	a.mu.Lock()
	defer a.mu.Unlock()

	var total int
	for _, c := range a.preRing {
		total += len(c.data)
	}
	out := make([]byte, 0, total)
	spans := make([]domain.MicroFragmentSpan, 0, len(a.preRing))
	var offset int64
	for i, c := range a.preRing {
		sp := c.span
		sp.Index = i
		sp.OffsetBytes = offset
		out = append(out, c.data...)
		spans = append(spans, sp)
		offset += sp.SizeBytes
	}
	return out, spans
}

func (a *BulkSegmentAccumulator) closeMicroLocked(now time.Time) {
	dur := now.Sub(a.microStart).Seconds()
	if dur <= 0 {
		dur = 0.033
	}
	raw := a.buf.Bytes()
	endOffset := a.microOffset + a.microBytes
	if endOffset > int64(len(raw)) {
		endOffset = int64(len(raw))
	}
	span := domain.MicroFragmentSpan{
		Index:           len(a.spans),
		OffsetBytes:     a.microOffset,
		SizeBytes:       endOffset - a.microOffset,
		StartTime:       a.microStart,
		DurationSeconds: dur,
		StartsWithIDR:   a.microStartsIDR,
	}
	a.spans = append(a.spans, span)

	// Maintain 5s RAM pre-buffer ring without touching disk.
	cp := make([]byte, span.SizeBytes)
	copy(cp, raw[a.microOffset:endOffset])
	a.preRing = append(a.preRing, preBufferChunk{span: span, data: cp})
	a.trimPreRingLocked(now)

	a.microOpen = false
	a.microBytes = 0
}

func (a *BulkSegmentAccumulator) trimPreRingLocked(now time.Time) {
	cutoff := now.Add(-a.cfg.PreBufferDuration)
	keepFrom := 0
	for keepFrom < len(a.preRing)-1 {
		endOfChunk := a.preRing[keepFrom].span.StartTime.Add(
			time.Duration(a.preRing[keepFrom].span.DurationSeconds * float64(time.Second)),
		)
		if endOfChunk.After(cutoff) {
			break
		}
		keepFrom++
	}
	if keepFrom > 0 {
		a.preRing = append([]preBufferChunk(nil), a.preRing[keepFrom:]...)
	}
}

func (a *BulkSegmentAccumulator) flushLocked(now time.Time) *FlushedBulkSegment {
	if a.buf.Len() == 0 {
		return nil
	}
	a.seqNum++
	dur := now.Sub(a.bulkStart).Seconds()
	if dur <= 0 {
		for _, sp := range a.spans {
			dur += sp.DurationSeconds
		}
	}
	if dur <= 0 {
		dur = 1.0
	}

	payload := make([]byte, a.buf.Len())
	copy(payload, a.buf.Bytes())

	spansCopy := make([]domain.MicroFragmentSpan, len(a.spans))
	copy(spansCopy, a.spans)

	frag := &domain.RecordingFragment{
		ID:              fmt.Sprintf("bulk_%s_%d_%d", a.streamID, a.bulkStart.Unix(), a.seqNum),
		TenantID:        a.tenantID,
		StreamID:        a.streamID,
		RecordingMode:   a.recordingMode,
		StartTime:       a.bulkStart,
		EndTime:         now,
		DurationSeconds: dur,
		FileSizeBytes:   int64(len(payload)),
		ContentType:     "video/iso.segment",
		Codec:           a.codec,
		SubFragments:    spansCopy,
		CreatedAt:       now,
	}

	a.buf.Reset()
	a.spans = a.spans[:0]
	a.microOpen = false
	a.microBytes = 0

	return &FlushedBulkSegment{
		Fragment: frag,
		Data:     payload,
	}
}
