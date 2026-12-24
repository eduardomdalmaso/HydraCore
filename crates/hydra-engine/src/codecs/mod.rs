//! Codec abstraction layer (Etapa 3.1):
//! - `CodecAdapter`: backend-agnostic decoder interface (Mock, FFmpeg software, FFmpeg CUVID/NVDEC).
//! - `BitstreamNormalizer`: protocol-independent normalization (Annex-B / AVCC -> canonical Annex-B CompressedPacket).

mod ffmpeg_child;
pub mod ffmpeg_budget;
pub mod ffmpeg_decoder;
pub mod ffmpeg_policy;
pub mod ffmpeg_stderr;
pub mod ffmpeg_timestamp;
pub mod h264;
pub mod h265;
pub mod mock_decoder;

use std::fmt;
use std::sync::Arc;

use crate::media::types::{CodecKind, CompressedPacket, PixelFormat, Timebase};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DecoderBackendKind {
    Mock,
    FfmpegSoftware,
    FfmpegCuvid,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DecoderCapabilities {
    pub backend: DecoderBackendKind,
    pub supported_codecs: Vec<CodecKind>,
    pub supported_formats: Vec<PixelFormat>,
    pub hardware_accelerated: bool,
}

#[derive(Debug, Clone)]
pub struct DecoderConfig {
    pub codec: CodecKind,
    pub extradata: Vec<u8>,
    pub output_format: PixelFormat,
    pub target_width: Option<u32>,
    pub target_height: Option<u32>,
}

#[derive(Debug, Clone)]
pub struct RawDecodedFrame {
    pub pts: i64,
    pub dts: i64,
    pub timebase: Timebase,
    pub timestamp_us: u64,
    pub width: u32,
    pub height: u32,
    pub pixel_format: PixelFormat,
    pub stride: u32,
    pub stream_epoch: u64,
    pub discontinuity: bool,
    pub data: Vec<u8>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum CodecError {
    NotConfigured,
    UnsupportedCodec(CodecKind),
    UnsupportedFormat(PixelFormat),
    InvalidBitstream(String),
    BackendError(String),
}

impl fmt::Display for CodecError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::NotConfigured => write!(f, "decoder not configured"),
            Self::UnsupportedCodec(c) => write!(f, "unsupported codec: {:?}", c),
            Self::UnsupportedFormat(p) => write!(f, "unsupported pixel format: {:?}", p),
            Self::InvalidBitstream(msg) => write!(f, "invalid bitstream: {}", msg),
            Self::BackendError(msg) => write!(f, "decoder backend error: {}", msg),
        }
    }
}

impl std::error::Error for CodecError {}

/// Backend-agnostic decoder contract (no routing or session ownership).
pub trait CodecAdapter: Send {
    fn backend_kind(&self) -> DecoderBackendKind;
    fn capabilities(&self) -> DecoderCapabilities;
    fn configure(&mut self, cfg: &DecoderConfig) -> Result<(), CodecError>;
    fn push_packet(&mut self, pkt: &CompressedPacket) -> Result<Vec<RawDecodedFrame>, CodecError>;
    fn flush(&mut self) -> Result<Vec<RawDecodedFrame>, CodecError>;
    fn reset(&mut self) -> Result<(), CodecError>;
}

/// Protocol-agnostic bitstream normalizer (shared by HydraRTSP and HydraRTMP).
pub trait BitstreamNormalizer: Send {
    fn codec(&self) -> CodecKind;
    fn configure_extradata(&mut self, extradata: &[u8]) -> Result<(), CodecError>;
    fn codec_config(&self) -> Option<Arc<[u8]>>;
    fn normalize_unit(
        &mut self,
        source_id: &Arc<str>,
        raw_unit: &[u8],
        avcc_framed: bool,
        pts: i64,
        dts: i64,
        duration: i64,
        timebase: Timebase,
        sequence: u64,
        stream_epoch: u64,
        discontinuity: bool,
    ) -> Result<Option<CompressedPacket>, CodecError>;
    fn reset(&mut self);
}
