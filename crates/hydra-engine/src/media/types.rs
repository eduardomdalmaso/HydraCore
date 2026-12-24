//! Canonical Phase 3 media contracts: CompressedPacket (HydraMedia) and DecodedFrame (HydraFrame).
//! Preserves full temporal provenance (PTS, DTS, Duration, Timebase), transport framing (PayloadFormat),
//! track separation (Video/Audio/Data), and session epoch (StreamEpoch) for clean reconnects.

use std::sync::Arc;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum MediaTrackKind {
    Video,
    Audio,
    Data,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum CodecKind {
    H264,
    H265,
    Aac,
    Opus,
    Unknown,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum PayloadFormat {
    AnnexB,
    Avcc,
    Raw,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum PixelFormat {
    Nv12,
    Rgb24,
    Bgr24,
}

impl PixelFormat {
    pub fn format_id(self) -> u32 {
        match self {
            Self::Rgb24 => 1,
            Self::Bgr24 => 2,
            Self::Nv12 => 3,
        }
    }

    pub fn bytes_for_dimensions(self, width: u32, height: u32) -> (u32, usize) {
        let w = width as usize;
        let h = height as usize;
        match self {
            Self::Rgb24 | Self::Bgr24 => (width * 3, w * h * 3),
            Self::Nv12 => (width, (w * h * 3) / 2),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Timebase {
    pub num: u32,
    pub den: u32,
}

impl Timebase {
    pub const RTP_90KHZ: Self = Self { num: 1, den: 90_000 };
    pub const RTMP_1KHZ: Self = Self { num: 1, den: 1_000 };
    pub const MICROSECONDS: Self = Self { num: 1, den: 1_000_000 };

    #[inline]
    pub fn to_microseconds(self, ticks: i64) -> u64 {
        if self.den == 0 || ticks <= 0 {
            return 0;
        }
        ((ticks as u128) * (self.num as u128) * 1_000_000u128 / (self.den as u128)) as u64
    }
}

/// Drop policy applied per track kind when a consumer queue overflows.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DropPolicy {
    /// Video: drop deltas until the next valid keyframe, re-injecting matching CodecConfig.
    GopAwareToKeyframe,
    /// Audio/Data: drop oldest queued packet and mark next delivered packet with discontinuity.
    DropOldest,
}

impl MediaTrackKind {
    pub fn default_drop_policy(self) -> DropPolicy {
        match self {
            Self::Video => DropPolicy::GopAwareToKeyframe,
            Self::Audio | Self::Data => DropPolicy::DropOldest,
        }
    }
}

/// Encoded media access unit routed zero-copy across HydraMedia consumers via Arc<[u8]>.
#[derive(Debug, Clone)]
pub struct CompressedPacket {
    pub source_id: Arc<str>,
    pub track_kind: MediaTrackKind,
    pub codec: CodecKind,
    pub payload_format: PayloadFormat,
    /// Matching SPS/PPS/VPS or audio extradata associated with this packet's GOP.
    pub codec_config: Option<Arc<[u8]>>,
    pub pts: i64,
    pub dts: i64,
    pub duration: i64,
    pub timebase: Timebase,
    pub timestamp_us: u64,
    pub is_keyframe: bool,
    pub is_corrupted: bool,
    pub sequence: u64,
    pub stream_epoch: u64,
    pub discontinuity: bool,
    pub data: Arc<[u8]>,
}

/// Decoded frame metadata published by HydraFrame into a Shared Memory Ring Buffer v2.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DecodedFrame {
    pub source_id: Arc<str>,
    pub pts: i64,
    pub dts: i64,
    pub timebase: Timebase,
    pub timestamp_us: u64,
    pub width: u32,
    pub height: u32,
    pub pixel_format: PixelFormat,
    pub stride: u32,
    pub shm_key: String,
    pub sequence_number: u64,
    pub stream_epoch: u64,
    pub discontinuity: bool,
}
