//! Explicit decoder backend selection policy for FfmpegDecoder (Software / Cuvid / Auto).

use std::process::Command;

use crate::codecs::{CodecError, DecoderBackendKind};
use crate::media::types::CodecKind;
use crate::transcode::detect_nvidia_gpu;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DecoderBackendPolicy {
    Software,
    Cuvid,
    Auto,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BackendSelection {
    pub kind: DecoderBackendKind,
    pub decoder_name: &'static str,
    pub fallback_reason: Option<String>,
}

pub fn find_ffmpeg_bin() -> String {
    for candidate in &["bin/ffmpeg", "./bin/ffmpeg", "bin/ffmpeg.exe"] {
        if std::path::Path::new(candidate).exists() {
            return candidate.to_string();
        }
    }
    "ffmpeg".to_string()
}

fn cuvid_name_for_codec(codec: CodecKind) -> Result<&'static str, CodecError> {
    match codec {
        CodecKind::H264 => Ok("h264_cuvid"),
        CodecKind::H265 => Ok("hevc_cuvid"),
        other => Err(CodecError::UnsupportedCodec(other)),
    }
}

fn software_name_for_codec(codec: CodecKind) -> Result<&'static str, CodecError> {
    match codec {
        CodecKind::H264 => Ok("h264"),
        CodecKind::H265 => Ok("hevc"),
        other => Err(CodecError::UnsupportedCodec(other)),
    }
}

pub fn ffmpeg_has_decoder(ffmpeg_bin: &str, decoder_name: &str) -> bool {
    let output = Command::new(ffmpeg_bin)
        .args(["-hide_banner", "-decoders"])
        .output();
    match output {
        Ok(out) if out.status.success() => {
            String::from_utf8_lossy(&out.stdout).contains(decoder_name)
        }
        _ => false,
    }
}

/// Resolves the concrete FFmpeg decoder backend honoring strict vs auto fallback policy.
pub fn resolve_backend(
    policy: DecoderBackendPolicy,
    codec: CodecKind,
    ffmpeg_bin: &str,
) -> Result<BackendSelection, CodecError> {
    let sw_name = software_name_for_codec(codec)?;
    match policy {
        DecoderBackendPolicy::Software => Ok(BackendSelection {
            kind: DecoderBackendKind::FfmpegSoftware,
            decoder_name: sw_name,
            fallback_reason: None,
        }),
        DecoderBackendPolicy::Cuvid => {
            let cuvid_name = cuvid_name_for_codec(codec)?;
            if detect_nvidia_gpu().is_none() {
                return Err(CodecError::BackendError(
                    "NVIDIA GPU not detected for forced Cuvid policy".into(),
                ));
            }
            if !ffmpeg_has_decoder(ffmpeg_bin, cuvid_name) {
                return Err(CodecError::BackendError(format!(
                    "FFmpeg decoder '{}' unavailable for forced Cuvid policy",
                    cuvid_name
                )));
            }
            Ok(BackendSelection {
                kind: DecoderBackendKind::FfmpegCuvid,
                decoder_name: cuvid_name,
                fallback_reason: None,
            })
        }
        DecoderBackendPolicy::Auto => {
            let cuvid_name = cuvid_name_for_codec(codec)?;
            if detect_nvidia_gpu().is_none() {
                return Ok(BackendSelection {
                    kind: DecoderBackendKind::FfmpegSoftware,
                    decoder_name: sw_name,
                    fallback_reason: Some("no NVIDIA GPU detected".into()),
                });
            }
            if !ffmpeg_has_decoder(ffmpeg_bin, cuvid_name) {
                return Ok(BackendSelection {
                    kind: DecoderBackendKind::FfmpegSoftware,
                    decoder_name: sw_name,
                    fallback_reason: Some(format!("FFmpeg decoder '{}' not built in", cuvid_name)),
                });
            }
            Ok(BackendSelection {
                kind: DecoderBackendKind::FfmpegCuvid,
                decoder_name: cuvid_name,
                fallback_reason: None,
            })
        }
    }
}
