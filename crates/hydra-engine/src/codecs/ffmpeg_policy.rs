//! Explicit decoder backend selection policy for FfmpegDecoder (Software / Cuvid / Auto)
//! with RAII CUVID session budget and free-VRAM check to prevent per-context VRAM exhaustion.

use std::env;
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};

use crate::codecs::{CodecError, DecoderBackendKind};
use crate::media::types::CodecKind;
use crate::transcode::detect_nvidia_gpu;

const DEFAULT_MAX_CUVID_SESSIONS: usize = 8;
const DEFAULT_MIN_FREE_VRAM_MB: u64 = 1024;

static ACTIVE_CUVID_SESSIONS: AtomicUsize = AtomicUsize::new(0);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CuvidBudget {
    pub max_sessions: usize,
    pub min_free_vram_mb: u64,
}

impl Default for CuvidBudget {
    fn default() -> Self {
        let max_sessions = env::var("HYDRA_MAX_CUVID_SESSIONS")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(DEFAULT_MAX_CUVID_SESSIONS);
        let min_free_vram_mb = env::var("HYDRA_MIN_CUVID_FREE_VRAM_MB")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(DEFAULT_MIN_FREE_VRAM_MB);
        Self {
            max_sessions,
            min_free_vram_mb,
        }
    }
}

/// RAII lease representing one active FFmpeg CUVID subprocess context.
/// Automatically releases the slot on drop (including reconfigure or panic).
#[derive(Debug)]
pub struct CuvidSessionLease;

impl Drop for CuvidSessionLease {
    fn drop(&mut self) {
        let _ = ACTIVE_CUVID_SESSIONS.try_update(Ordering::AcqRel, Ordering::Acquire, |c| {
            c.checked_sub(1)
        });
    }
}

pub fn active_cuvid_sessions() -> usize {
    ACTIVE_CUVID_SESSIONS.load(Ordering::Acquire)
}

pub fn try_acquire_cuvid_lease(max_sessions: usize) -> Option<CuvidSessionLease> {
    if max_sessions == 0 {
        return None;
    }
    ACTIVE_CUVID_SESSIONS
        .try_update(Ordering::AcqRel, Ordering::Acquire, |cur| {
            if cur < max_sessions {
                Some(cur + 1)
            } else {
                None
            }
        })
        .ok()
        .map(|_| CuvidSessionLease)
}

pub fn query_gpu_free_vram_mb() -> Option<u64> {
    let out = Command::new("nvidia-smi")
        .args(["--query-gpu=memory.free", "--format=csv,noheader,nounits"])
        .output()
        .ok()?;
    if !out.status.success() {
        return None;
    }
    String::from_utf8_lossy(&out.stdout)
        .lines()
        .next()?
        .trim()
        .parse::<u64>()
        .ok()
}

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

/// Resolves the concrete FFmpeg decoder backend honoring strict vs auto fallback policy
/// and CUVID session/VRAM budget (RAII lease returned when CUVID is selected).
pub fn resolve_backend_with_budget(
    policy: DecoderBackendPolicy,
    codec: CodecKind,
    ffmpeg_bin: &str,
    budget: CuvidBudget,
    free_vram_mb: Option<u64>,
) -> Result<(BackendSelection, Option<CuvidSessionLease>), CodecError> {
    let sw_name = software_name_for_codec(codec)?;
    match policy {
        DecoderBackendPolicy::Software => Ok((
            BackendSelection {
                kind: DecoderBackendKind::FfmpegSoftware,
                decoder_name: sw_name,
                fallback_reason: None,
            },
            None,
        )),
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
            let lease = try_acquire_cuvid_lease(usize::MAX);
            Ok((
                BackendSelection {
                    kind: DecoderBackendKind::FfmpegCuvid,
                    decoder_name: cuvid_name,
                    fallback_reason: None,
                },
                lease,
            ))
        }
        DecoderBackendPolicy::Auto => {
            let cuvid_name = cuvid_name_for_codec(codec)?;
            if detect_nvidia_gpu().is_none() {
                return Ok((
                    BackendSelection {
                        kind: DecoderBackendKind::FfmpegSoftware,
                        decoder_name: sw_name,
                        fallback_reason: Some("no NVIDIA GPU detected".into()),
                    },
                    None,
                ));
            }
            if !ffmpeg_has_decoder(ffmpeg_bin, cuvid_name) {
                return Ok((
                    BackendSelection {
                        kind: DecoderBackendKind::FfmpegSoftware,
                        decoder_name: sw_name,
                        fallback_reason: Some(format!("FFmpeg decoder '{}' not built in", cuvid_name)),
                    },
                    None,
                ));
            }
            if let Some(free_mb) = free_vram_mb {
                if free_mb < budget.min_free_vram_mb {
                    return Ok((
                        BackendSelection {
                            kind: DecoderBackendKind::FfmpegSoftware,
                            decoder_name: sw_name,
                            fallback_reason: Some(format!(
                                "insufficient free VRAM ({} MB < {} MB budget)",
                                free_mb, budget.min_free_vram_mb
                            )),
                        },
                        None,
                    ));
                }
            }
            match try_acquire_cuvid_lease(budget.max_sessions) {
                Some(lease) => Ok((
                    BackendSelection {
                        kind: DecoderBackendKind::FfmpegCuvid,
                        decoder_name: cuvid_name,
                        fallback_reason: None,
                    },
                    Some(lease),
                )),
                None => Ok((
                    BackendSelection {
                        kind: DecoderBackendKind::FfmpegSoftware,
                        decoder_name: sw_name,
                        fallback_reason: Some(format!(
                            "CUVID session budget reached ({} active / {} max)",
                            active_cuvid_sessions(),
                            budget.max_sessions
                        )),
                    },
                    None,
                )),
            }
        }
    }
}

/// Backwards-compatible wrapper using default env-configured `CuvidBudget`.
pub fn resolve_backend(
    policy: DecoderBackendPolicy,
    codec: CodecKind,
    ffmpeg_bin: &str,
) -> Result<BackendSelection, CodecError> {
    let (sel, lease) = resolve_backend_with_budget(
        policy,
        codec,
        ffmpeg_bin,
        CuvidBudget::default(),
        query_gpu_free_vram_mb(),
    )?;
    // Stateless lookup wrapper: release the transient lease immediately so it never leaks.
    drop(lease);
    Ok(sel)
}
