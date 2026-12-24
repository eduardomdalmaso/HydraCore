package domain

// MediaRepresentation explicitly distinguishes compressed transport payloads from decoded pixel frames.
// HydraMedia operates on CompressedPacket; HydraFrame (optional decode) operates on DecodedFrame.
type MediaRepresentation string

const (
	MediaRepresentationCompressed MediaRepresentation = "compressed"
	MediaRepresentationDecoded    MediaRepresentation = "decoded"
)

// MediaTrackKind distinguishes video, audio, and auxiliary data tracks for independent drop/continuity policies.
type MediaTrackKind string

const (
	TrackKindVideo MediaTrackKind = "video"
	TrackKindAudio MediaTrackKind = "audio"
	TrackKindData  MediaTrackKind = "data"
)

// PayloadFormat identifies the bitstream framing carried inside CompressedPacket.Data.
type PayloadFormat string

const (
	PayloadFormatAnnexB PayloadFormat = "annexb"
	PayloadFormatAVCC   PayloadFormat = "avcc"
	PayloadFormatRaw    PayloadFormat = "raw"
)

// Timebase expresses packet/frame timestamp ticks as a rational fraction (Num / Den seconds).
type Timebase struct {
	Num uint32 `json:"num"`
	Den uint32 `json:"den"`
}

// ToMicroseconds converts a timestamp expressed in this Timebase into microseconds.
func (tb Timebase) ToMicroseconds(ticks int64) uint64 {
	if tb.Den == 0 || ticks <= 0 {
		return 0
	}
	return uint64(ticks) * uint64(tb.Num) * 1_000_000 / uint64(tb.Den)
}

// CompressedPacket represents an encoded media access unit produced by HydraRTSP/HydraRTMP
// and routed by HydraMedia without forcing decoding.
type CompressedPacket struct {
	SourceID      string         `json:"source_id"`
	TrackKind     MediaTrackKind `json:"track_kind"`
	Codec         string         `json:"codec"`                  // e.g. "h264", "h265", "aac", "opus"
	PayloadFormat PayloadFormat  `json:"payload_format"`         // e.g. "annexb", "avcc", "raw"
	CodecConfig   []byte         `json:"codec_config,omitempty"` // SPS/PPS/VPS or extradata for this GOP
	PTS           int64          `json:"pts"`
	DTS           int64          `json:"dts"`
	Duration      int64          `json:"duration,omitempty"`
	Timebase      Timebase       `json:"timebase"`
	TimestampUs   uint64         `json:"timestamp_us"`
	IsKeyframe    bool           `json:"is_keyframe"`
	IsCorrupted   bool           `json:"is_corrupted,omitempty"`
	Sequence      uint64         `json:"sequence"`
	StreamEpoch   uint64         `json:"stream_epoch"`
	Discontinuity bool           `json:"discontinuity,omitempty"`
	Data          []byte         `json:"-"`
}

// DecodedFrame represents a decoded video frame produced by HydraFrame for AI/analytics consumers.
// HydraMedia does not depend on HydraFrame; passthrough consumers never trigger decoding.
type DecodedFrame struct {
	SourceID       string   `json:"source_id"`
	PTS            int64    `json:"pts"`
	DTS            int64    `json:"dts"`
	Timebase       Timebase `json:"timebase"`
	TimestampUs    uint64   `json:"timestamp_us"`
	Width          uint32   `json:"width"`
	Height         uint32   `json:"height"`
	PixelFormat    string   `json:"pixel_format"` // e.g. "nv12", "rgb24", "bgr24"
	Stride         uint32   `json:"stride"`
	SHMKey         string   `json:"shm_key,omitempty"`
	SequenceNumber uint64   `json:"sequence_number"`
	StreamEpoch    uint64   `json:"stream_epoch"`
	Discontinuity  bool     `json:"discontinuity,omitempty"`
}
