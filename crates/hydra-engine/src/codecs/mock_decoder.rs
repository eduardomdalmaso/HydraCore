//! Deterministic MockDecoder implementing CodecAdapter for GPU-free unit/integration testing.
//! Preserves PTS, DTS, Timebase, StreamEpoch, Discontinuity, and Stride end-to-end.

use crate::codecs::{
    CodecAdapter, CodecError, DecoderBackendKind, DecoderCapabilities, DecoderConfig, RawDecodedFrame,
};
use crate::media::types::{CodecKind, CompressedPacket, PixelFormat};

pub struct MockDecoder {
    config: Option<DecoderConfig>,
    awaiting_keyframe: bool,
    decoded_count: u64,
}

impl MockDecoder {
    pub fn new() -> Self {
        Self {
            config: None,
            awaiting_keyframe: true,
            decoded_count: 0,
        }
    }

    pub fn decoded_count(&self) -> u64 {
        self.decoded_count
    }
}

impl Default for MockDecoder {
    fn default() -> Self {
        Self::new()
    }
}

impl CodecAdapter for MockDecoder {
    fn backend_kind(&self) -> DecoderBackendKind {
        DecoderBackendKind::Mock
    }

    fn capabilities(&self) -> DecoderCapabilities {
        DecoderCapabilities {
            backend: DecoderBackendKind::Mock,
            supported_codecs: vec![CodecKind::H264, CodecKind::H265],
            supported_formats: vec![PixelFormat::Nv12, PixelFormat::Rgb24, PixelFormat::Bgr24],
            hardware_accelerated: false,
        }
    }

    fn configure(&mut self, cfg: &DecoderConfig) -> Result<(), CodecError> {
        match cfg.codec {
            CodecKind::H264 | CodecKind::H265 => {}
            other => return Err(CodecError::UnsupportedCodec(other)),
        }
        self.config = Some(cfg.clone());
        self.awaiting_keyframe = true;
        Ok(())
    }

    fn push_packet(&mut self, pkt: &CompressedPacket) -> Result<Vec<RawDecodedFrame>, CodecError> {
        let cfg = self.config.as_ref().ok_or(CodecError::NotConfigured)?;
        if pkt.is_corrupted {
            self.awaiting_keyframe = true;
            return Ok(Vec::new());
        }
        if pkt.discontinuity && !pkt.is_keyframe {
            self.awaiting_keyframe = true;
        }
        if self.awaiting_keyframe {
            if !pkt.is_keyframe {
                return Ok(Vec::new());
            }
            self.awaiting_keyframe = false;
        }

        let width = cfg.target_width.unwrap_or(64);
        let height = cfg.target_height.unwrap_or(36);
        let (stride, byte_len) = cfg.output_format.bytes_for_dimensions(width, height);
        let fill = (pkt.sequence & 0xFF) as u8;
        let data = vec![fill; byte_len];

        self.decoded_count += 1;
        Ok(vec![RawDecodedFrame {
            pts: pkt.pts,
            dts: pkt.dts,
            timebase: pkt.timebase,
            timestamp_us: pkt.timestamp_us,
            width,
            height,
            pixel_format: cfg.output_format,
            stride,
            stream_epoch: pkt.stream_epoch,
            discontinuity: pkt.discontinuity,
            data,
        }])
    }

    fn flush(&mut self) -> Result<Vec<RawDecodedFrame>, CodecError> {
        Ok(Vec::new())
    }

    fn reset(&mut self) -> Result<(), CodecError> {
        self.awaiting_keyframe = true;
        Ok(())
    }
}
