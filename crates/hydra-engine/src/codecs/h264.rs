//! H.264 bitstream normalizer: converts RTSP Annex-B and RTMP AVCC into canonical Annex-B CompressedPackets,
//! caching SPS/PPS parameter sets so every keyframe carries its exact matching CodecConfig.

use std::sync::Arc;

use crate::codecs::{BitstreamNormalizer, CodecError};
use crate::media::types::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, Timebase};

const START_CODE: [u8; 4] = [0x00, 0x00, 0x00, 0x01];

pub struct H264Normalizer {
    sps: Option<Vec<u8>>,
    pps: Option<Vec<u8>>,
    cached_config: Option<Arc<[u8]>>,
}

impl H264Normalizer {
    pub fn new() -> Self {
        Self {
            sps: None,
            pps: None,
            cached_config: None,
        }
    }

    fn rebuild_config(&mut self) {
        if let (Some(sps), Some(pps)) = (&self.sps, &self.pps) {
            let mut out = Vec::with_capacity(8 + sps.len() + pps.len());
            out.extend_from_slice(&START_CODE);
            out.extend_from_slice(sps);
            out.extend_from_slice(&START_CODE);
            out.extend_from_slice(pps);
            self.cached_config = Some(out.into());
        }
    }

    fn inspect_nal(&mut self, nal: &[u8], is_keyframe: &mut bool) {
        if nal.is_empty() {
            return;
        }
        match nal[0] & 0x1F {
            7 => {
                self.sps = Some(nal.to_vec());
                self.rebuild_config();
            }
            8 => {
                self.pps = Some(nal.to_vec());
                self.rebuild_config();
            }
            5 => *is_keyframe = true,
            _ => {}
        }
    }
}

impl Default for H264Normalizer {
    fn default() -> Self {
        Self::new()
    }
}

impl BitstreamNormalizer for H264Normalizer {
    fn codec(&self) -> CodecKind {
        CodecKind::H264
    }

    fn configure_extradata(&mut self, extradata: &[u8]) -> Result<(), CodecError> {
        if extradata.is_empty() {
            return Ok(());
        }
        // Accept either AVCDecoderConfigurationRecord (starts with version 0x01) or Annex-B SPS/PPS.
        if extradata.len() >= 7 && extradata[0] == 0x01 && !extradata.starts_with(&[0, 0, 1]) {
            let annexb = crate::rtmp::extract_sps_pps_from_avcc(extradata)
                .ok_or_else(|| CodecError::InvalidBitstream("invalid AVCC configuration".into()))?;
            if annexb.is_empty() {
                return Err(CodecError::InvalidBitstream("empty AVCC configuration".into()));
            }
            let mut dummy_key = false;
            for nal in split_annexb_nals(&annexb) {
                self.inspect_nal(nal, &mut dummy_key);
            }
            return Ok(());
        }
        let mut dummy_key = false;
        for nal in split_annexb_nals(extradata) {
            self.inspect_nal(nal, &mut dummy_key);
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
            return Err(CodecError::InvalidBitstream("empty H.264 unit".into()));
        }

        let annexb_bytes = if avcc_framed {
            let mut converted = Vec::with_capacity(raw_unit.len() + 16);
            crate::rtmp::convert_avcc_to_annexb(raw_unit, &mut converted);
            if converted.is_empty() {
                return Err(CodecError::InvalidBitstream("truncated AVCC NALU length".into()));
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
            if nal.is_empty() {
                continue;
            }
            let nal_type = nal[0] & 0x1F;
            if (1..=5).contains(&nal_type) {
                has_vcl = true;
            }
            self.inspect_nal(nal, &mut is_keyframe);
        }

        // Pure parameter-set updates (SPS/PPS only) cache config without emitting a standalone video packet.
        if !has_vcl {
            return Ok(None);
        }

        let ts_us = timebase.to_microseconds(pts);
        Ok(Some(CompressedPacket {
            source_id: Arc::clone(source_id),
            track_kind: MediaTrackKind::Video,
            codec: CodecKind::H264,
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
        self.sps = None;
        self.pps = None;
        self.cached_config = None;
    }
}

pub(crate) fn starts_with_start_code(data: &[u8]) -> bool {
    data.starts_with(&[0x00, 0x00, 0x01]) || data.starts_with(&[0x00, 0x00, 0x00, 0x01])
}

pub(crate) fn split_annexb_nals(data: &[u8]) -> Vec<&[u8]> {
    let mut nals = Vec::new();
    let mut i = 0;
    let mut start: Option<usize> = None;

    while i < data.len() {
        let sc_len = if i + 4 <= data.len() && data[i..i + 4] == START_CODE {
            4
        } else if i + 3 <= data.len() && data[i..i + 3] == [0x00, 0x00, 0x01] {
            3
        } else {
            0
        };
        if sc_len > 0 {
            if let Some(s) = start {
                if s < i {
                    nals.push(&data[s..i]);
                }
            }
            i += sc_len;
            start = Some(i);
        } else {
            i += 1;
        }
    }
    if let Some(s) = start {
        if s < data.len() {
            nals.push(&data[s..]);
        }
    } else if !data.is_empty() {
        nals.push(data);
    }
    nals
}
