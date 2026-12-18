package domain

// AnnexBFrame represents a complete reassembled H.264/H.265 Annex-B access unit
// stamped with the camera's monotonic 90kHz RTP media clock in microseconds.
type AnnexBFrame struct {
	Data        []byte
	TimestampUs uint64
	IsKeyframe  bool
	Codec       string
}
