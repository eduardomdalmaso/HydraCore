package domain

// MediaRepresentation explicitly distinguishes compressed transport payloads from decoded pixel frames.
// HydraMedia operates on CompressedPacket; HydraFrame (optional decode) operates on DecodedFrame.
type MediaRepresentation string

const (
	MediaRepresentationCompressed MediaRepresentation = "compressed"
	MediaRepresentationDecoded    MediaRepresentation = "decoded"
)

// CompressedPacket represents an encoded media access unit (e.g. H.264/H.265 Annex-B, Opus/AAC)
// produced by HydraRTSP/HydraRTMP and routed by HydraMedia without forcing decoding.
type CompressedPacket struct {
	SourceID    string `json:"source_id"`
	Codec       string `json:"codec"`
	TimestampUs uint64 `json:"timestamp_us"`
	IsKeyframe  bool   `json:"is_keyframe"`
	Data        []byte `json:"-"`
}

// DecodedFrame represents a decoded video frame produced by HydraFrame for AI/analytics consumers.
// HydraMedia does not depend on HydraFrame; passthrough consumers never trigger decoding.
type DecodedFrame struct {
	SourceID    string `json:"source_id"`
	TimestampUs uint64 `json:"timestamp_us"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	PixelFormat string `json:"pixel_format"` // e.g. "nv12", "rgb24", "bgr24"
	SHMKey      string `json:"shm_key,omitempty"`
}
