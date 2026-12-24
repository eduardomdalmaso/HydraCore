//! H.265 / HEVC bitstream normalizer: extracts VPS/SPS/PPS parameter sets and detects IRAP keyframes
//! (BLA/IDR/CRA NAL types 16..=21), emitting canonical Annex-B CompressedPackets.

use std::sync::Arc;

use crate::codecs::h264::{split_annexb_nals, starts_with_start_code};
use crate::codecs::{BitstreamNormalizer, CodecError};
use crate::media::types::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, Timebase};

const START_CODE: [u8; 4] = [0x00, 0x00, 0x00, 0x01];

pub struct H265Normalizer {
    vps: Option<Vec<u8>>,
    sps: Option<Vec<u8>>,
    pps: Option<Vec<u8>>,
    cached_config: Option<Arc<[u8]>>,
}

impl H265Normalizer {
    pub fn new() -> Self {
        Self {
            vps: None,
            sps: None,
            pps: None,
            cached_config: None,
        }
    }

    fn rebuild_config(&mut self) {
        if let (Some(vps), Some(sps), Some(pps)) = (&self.vps, &self.sps, &self.pps) {
            let mut out = Vec::with_capacity(12 + vps.len() + sps.len() + pps.len());
            out.extend_from_slice(&START_CODE);
            out.extend_from_slice(vps);
            out.extend_from_slice(&START_CODE);
            out.extend_from_slice(sps);
            out.extend_from_slice(&START_CODE);
            out.extend_from_slice(pps);
            self.cached_config = Some(out.into());
        }
    }

    fn inspect_nal(&mut self, nal: &[u8], is_keyframe: &mut bool, has_vcl: &mut bool) {
        if nal.len() < 2 {
            return;
        }
        let nal_type = (nal[0] >> 1) & 0x3F;
        match nal_type {
            32 => {
                self.vps = Some(nal.to_vec());
                self.rebuild_config();
            }
            33 => {
                self.sps = Some(nal.to_vec());
                self.rebuild_config();
            }
            34 => {
                self.pps = Some(nal.to_vec());
                self.rebuild_config();
            }
            16..=21 => {
                *is_keyframe = true;
                *has_vcl = true;
            }
            0..=31 => *has_vcl = true,
            _ => {}
        }
    }
}

impl Default for H265Normalizer {
    fn default() -> Self {
        Self::new()
    }
}

impl BitstreamNormalizer for H265Normalizer {
    fn codec(&self) -> CodecKind {
        CodecKind::H265
    }

    fn configure_extradata(&mut self, extradata: &[u8]) -> Result<(), CodecError> {
        let mut dummy_key = false;
        let mut dummy_vcl = false;
        for nal in split_annexb_nals(extradata) {
            self.inspect_nal(nal, &mut dummy_key, &mut dummy_vcl);
        }
        Ok(())
    }

    fn codec_config(&self) -> Option<Arc<[u8]>> {
        self.cached_config.clone()
    }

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
    ) -> Result<Option<CompressedPacket>, CodecError> {
        if raw_unit.is_empty() {
            return Err(CodecError::InvalidBitstream("empty H.265 unit".into()));
        }

        let annexb_bytes = if avcc_framed {
            let mut converted = Vec::with_capacity(raw_unit.len() + 16);
            crate::rtmp::convert_avcc_to_annexb(raw_unit, &mut converted);
            if converted.is_empty() {
                return Err(CodecError::InvalidBitstream("truncated HVCC NALU length".into()));
            }
            converted
        } else if starts_with_start_code(raw_unit) {
            raw_unit.to_vec()
        } else {
            let mut v = Vec::with_capacity(4 + raw_unit.len());
            v.extend_from_slice(&START_CODE);
            v.extend_from_slice(raw_unit);
            v
        };

        let mut is_keyframe = false;
        let mut has_vcl = false;
        for nal in split_annexb_nals(&annexb_bytes) {
            self.inspect_nal(nal, &mut is_keyframe, &mut has_vcl);
        }
        if !has_vcl {
            return Ok(None);
        }

        let ts_us = timebase.to_microseconds(pts);
        Ok(Some(CompressedPacket {
            source_id: Arc::clone(source_id),
            track_kind: MediaTrackKind::Video,
            codec: CodecKind::H265,
            payload_format: PayloadFormat::AnnexB,
            codec_config: if is_keyframe { self.cached_config.clone() } else { None },
            pts,
            dts,
            duration,
            timebase,
            timestamp_us: ts_us,
            is_keyframe,
            is_corrupted: false,
            sequence,
            stream_epoch,
            discontinuity,
            data: annexb_bytes.into(),
        }))
    }

    fn reset(&mut self) {
        self.vps = None;
        self.sps = None;
        self.pps = None;
        self.cached_config = None;
    }
}
