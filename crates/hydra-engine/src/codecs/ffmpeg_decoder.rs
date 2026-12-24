//! FFmpeg subprocess CodecAdapter with explicit backend policy (`Software`, `Cuvid`, `Auto`),
//! zero shell intermediate, dedicated pipe threads, crash recovery with backoff, and `TimestampTracker`.

use std::thread;
use std::time::{Duration, Instant};

use crossbeam_channel::{TryRecvError, TrySendError};

use crate::codecs::ffmpeg_budget::{query_mem_available_mb, SoftwareBudget};
use crate::codecs::ffmpeg_child::RunningChild;
use crate::codecs::ffmpeg_policy::{
    find_ffmpeg_bin, query_gpu_free_vram_mb, resolve_backend_with_budgets, BackendSelection,
    CuvidBudget, DecoderBackendPolicy, DecoderLease,
};
use crate::codecs::ffmpeg_timestamp::TimestampTracker;
use crate::codecs::{
    CodecAdapter, CodecError, DecoderBackendKind, DecoderCapabilities, DecoderConfig, RawDecodedFrame,
};
use crate::media::types::{CodecKind, CompressedPacket, PixelFormat, Timebase};

const MAX_FRAME_BYTES: usize = 64 * 1024 * 1024; // 64 MiB hard cap (above 8K RGB24)
const RESPAWN_COOLDOWN: Duration = Duration::from_millis(250);
const MAX_LATENCY_SAMPLES: usize = 4096;

pub struct FfmpegDecoder {
    ffmpeg_bin: String,
    policy: DecoderBackendPolicy,
    selection: Option<BackendSelection>,
    budget_lease: Option<DecoderLease>,
    config: Option<DecoderConfig>,
    proc: Option<RunningChild>,
    stamps: TimestampTracker,
    decode_e2e_samples_us: Vec<u64>,
    awaiting_keyframe: bool,
    sent_extradata: bool,
    pending_discontinuity: bool,
    crash_recoveries: u64,
    last_spawn_at: Option<Instant>,
    width: u32,
    height: u32,
    stride: u32,
    frame_bytes: usize,
}

impl FfmpegDecoder {
    pub fn new(policy: DecoderBackendPolicy) -> Self {
        Self::with_bin(find_ffmpeg_bin(), policy)
    }

    pub fn with_bin(ffmpeg_bin: String, policy: DecoderBackendPolicy) -> Self {
        Self {
            ffmpeg_bin,
            policy,
            selection: None,
            budget_lease: None,
            config: None,
            proc: None,
            stamps: TimestampTracker::default(),
            decode_e2e_samples_us: Vec::new(),
            awaiting_keyframe: true,
            sent_extradata: false,
            pending_discontinuity: false,
            crash_recoveries: 0,
            last_spawn_at: None,
            width: 0,
            height: 0,
            stride: 0,
            frame_bytes: 0,
        }
    }

    pub fn active_backend(&self) -> Option<DecoderBackendKind> {
        self.selection.as_ref().map(|s| s.kind)
    }

    pub fn fallback_reason(&self) -> Option<&str> {
        self.selection.as_ref().and_then(|s| s.fallback_reason.as_deref())
    }

    pub fn crash_recoveries(&self) -> u64 {
        self.crash_recoveries
    }

    pub fn child_pid(&self) -> Option<u32> {
        self.proc.as_ref().map(|p| p.child.id())
    }

    pub fn stderr_tail(&self) -> String {
        self.proc.as_ref().map(|p| p.stderr_ring.tail()).unwrap_or_default()
    }

    pub fn take_decode_e2e_samples_us(&mut self) -> Vec<u64> {
        std::mem::take(&mut self.decode_e2e_samples_us)
    }

    fn spawn_process(&mut self) -> Result<(), CodecError> {
        let cfg = self.config.as_ref().ok_or(CodecError::NotConfigured)?;
        let sel = self.selection.as_ref().ok_or(CodecError::NotConfigured)?;
        let child = RunningChild::spawn(
            &self.ffmpeg_bin,
            cfg.codec,
            cfg.output_format,
            sel.kind,
            sel.decoder_name,
            self.frame_bytes,
        )?;
        self.sent_extradata = false;
        self.last_spawn_at = Some(Instant::now());
        self.proc = Some(child);
        Ok(())
    }

    fn drain_ready_frames(&mut self, wait_eof: bool) -> Vec<RawDecodedFrame> {
        let cfg = match &self.config {
            Some(c) => c,
            None => return Vec::new(),
        };
        let proc = match &self.proc {
            Some(p) => p,
            None => return Vec::new(),
        };
        let mut out = Vec::new();
        loop {
            let next_raw = if wait_eof {
                proc.stdout_rx.recv_timeout(Duration::from_secs(2)).ok()
            } else {
                match proc.stdout_rx.try_recv() {
                    Ok(v) => Some(v),
                    Err(TryRecvError::Empty) | Err(TryRecvError::Disconnected) => None,
                }
            };
            let data = match next_raw {
                Some(d) => d,
                None => break,
            };
            let stamp = self.stamps.pop_next_presentation();
            let (pts, dts, timebase, ts_us, epoch, disc) = match stamp {
                Some(s) => {
                    if self.decode_e2e_samples_us.len() < MAX_LATENCY_SAMPLES {
                        self.decode_e2e_samples_us.push(s.enqueued_at.elapsed().as_micros() as u64);
                    }
                    (s.pts, s.dts, s.timebase, s.timestamp_us, s.stream_epoch, s.discontinuity)
                }
                None => (0, 0, Timebase::RTP_90KHZ, 0, 1, true),
            };
            out.push(RawDecodedFrame {
                pts,
                dts,
                timebase,
                timestamp_us: ts_us,
                width: self.width,
                height: self.height,
                pixel_format: cfg.output_format,
                stride: self.stride,
                stream_epoch: epoch,
                discontinuity: disc || self.pending_discontinuity,
                data,
            });
            self.pending_discontinuity = false;
        }
        out
    }

    fn ensure_alive(&mut self) -> Result<bool, CodecError> {
        let dead = match &mut self.proc {
            Some(p) => matches!(p.child.try_wait(), Ok(Some(_)) | Err(_)),
            None => true,
        };
        if !dead {
            return Ok(false);
        }
        if let Some(mut old) = self.proc.take() {
            old.shutdown();
            self.crash_recoveries += 1;
            self.pending_discontinuity = true;
            self.awaiting_keyframe = true;
            self.stamps.clear_epoch(0);
            if let Some(last) = self.last_spawn_at {
                if last.elapsed() < RESPAWN_COOLDOWN {
                    thread::sleep(RESPAWN_COOLDOWN.saturating_sub(last.elapsed()));
                }
            }
        }
        self.spawn_process()?;
        Ok(true)
    }
}

impl CodecAdapter for FfmpegDecoder {
    fn backend_kind(&self) -> DecoderBackendKind {
        self.selection.as_ref().map(|s| s.kind).unwrap_or(DecoderBackendKind::FfmpegSoftware)
    }

    fn capabilities(&self) -> DecoderCapabilities {
        let kind = self.backend_kind();
        DecoderCapabilities {
            backend: kind,
            supported_codecs: vec![CodecKind::H264, CodecKind::H265],
            supported_formats: vec![PixelFormat::Nv12, PixelFormat::Rgb24, PixelFormat::Bgr24],
            hardware_accelerated: kind == DecoderBackendKind::FfmpegCuvid,
        }
    }

    fn configure(&mut self, cfg: &DecoderConfig) -> Result<(), CodecError> {
        let width = cfg.target_width.ok_or_else(|| CodecError::InvalidBitstream("target_width required".into()))?;
        let height = cfg.target_height.ok_or_else(|| CodecError::InvalidBitstream("target_height required".into()))?;
        if width == 0 || height == 0 {
            return Err(CodecError::InvalidBitstream("zero dimensions".into()));
        }
        let pixels = (width as usize)
            .checked_mul(height as usize)
            .ok_or_else(|| CodecError::InvalidBitstream("dimension overflow".into()))?;
        let (stride, frame_bytes) = cfg.output_format.bytes_for_dimensions(width, height);
        if pixels == 0 || frame_bytes == 0 || frame_bytes > MAX_FRAME_BYTES {
            return Err(CodecError::InvalidBitstream("frame size out of bounds".into()));
        }

        // Release any previous budget lease before requesting a new one on reconfigure.
        self.budget_lease = None;
        let (selection, lease) = resolve_backend_with_budgets(
            self.policy, cfg.codec, &self.ffmpeg_bin,
            CuvidBudget::default(), query_gpu_free_vram_mb(),
            SoftwareBudget::default(), query_mem_available_mb(),
        )?;
        if let Some(mut old) = self.proc.take() {
            old.shutdown();
        }
        self.width = width;
        self.height = height;
        self.stride = stride;
        self.frame_bytes = frame_bytes;
        self.selection = Some(selection);
        self.budget_lease = lease;
        self.config = Some(cfg.clone());
        self.awaiting_keyframe = true;
        self.sent_extradata = false;
        self.stamps.clear_epoch(0);
        self.spawn_process()
    }

    fn push_packet(&mut self, pkt: &CompressedPacket) -> Result<Vec<RawDecodedFrame>, CodecError> {
        if self.config.is_none() {
            return Err(CodecError::NotConfigured);
        }
        if pkt.is_corrupted {
            self.pending_discontinuity = true;
            return Ok(self.drain_ready_frames(false));
        }
        let _ = self.ensure_alive()?;
        // Always drain decoded frames BEFORE writing to stdin to prevent circular
        // pipe deadlock (stdout full -> ffmpeg blocks writing stdout -> stops reading stdin).
        let mut out = self.drain_ready_frames(false);
        if self.awaiting_keyframe {
            if !pkt.is_keyframe {
                return Ok(out);
            }
            self.awaiting_keyframe = false;
        }

        let extradata = if !self.sent_extradata {
            pkt.codec_config
                .as_deref()
                .map(|s| s.to_vec())
                .or_else(|| self.config.as_ref().map(|c| c.extradata.clone()))
        } else {
            None
        };

        // Helper: enqueue bytes to stdin thread without deadlocking if stdout is full.
        // While stdin_tx is full, actively drain stdout_rx so FFmpeg can keep progressing.
        let send_buf = |this: &mut Self, mut data: Vec<u8>, out: &mut Vec<RawDecodedFrame>| -> Result<(), CodecError> {
            let deadline = Instant::now() + Duration::from_secs(5);
            loop {
                out.extend(this.drain_ready_frames(false));
                let tx_opt = this.proc.as_ref().and_then(|p| p.stdin_tx.as_ref());
                let Some(tx) = tx_opt else {
                    return Err(CodecError::BackendError("ffmpeg stdin channel closed".into()));
                };
                match tx.try_send(data) {
                    Ok(()) => return Ok(()),
                    Err(TrySendError::Disconnected(_)) => {
                        let tail = this.proc.as_ref().map(|p| p.stderr_ring.tail()).unwrap_or_default();
                        return Err(CodecError::BackendError(format!("stdin writer disconnected ({})", tail)));
                    }
                    Err(TrySendError::Full(returned)) => {
                        data = returned;
                        if Instant::now() >= deadline {
                            let tail = this.proc.as_ref().map(|p| p.stderr_ring.tail()).unwrap_or_default();
                            return Err(CodecError::BackendError(format!("stdin writer backpressure timeout ({})", tail)));
                        }
                        thread::sleep(Duration::from_millis(2));
                    }
                }
            }
        };

        if let Some(ref ed) = extradata {
            if !ed.is_empty() {
                send_buf(self, ed.clone(), &mut out)?;
            }
            self.sent_extradata = true;
        }
        send_buf(self, pkt.data.to_vec(), &mut out)?;
        self.stamps.push(pkt);
        out.extend(self.drain_ready_frames(false));
        Ok(out)
    }

    fn flush(&mut self) -> Result<Vec<RawDecodedFrame>, CodecError> {
        if let Some(ref mut p) = self.proc {
            drop(p.stdin_tx.take());
        }
        let frames = self.drain_ready_frames(true);
        if let Some(mut old) = self.proc.take() {
            old.shutdown();
        }
        self.awaiting_keyframe = true;
        self.sent_extradata = false;
        Ok(frames)
    }

    fn reset(&mut self) -> Result<(), CodecError> {
        if let Some(mut old) = self.proc.take() {
            old.shutdown();
        }
        self.stamps.clear_epoch(0);
        self.awaiting_keyframe = true;
        self.sent_extradata = false;
        self.pending_discontinuity = true;
        if self.config.is_some() {
            self.spawn_process()?;
        }
        Ok(())
    }
}

impl Drop for FfmpegDecoder {
    fn drop(&mut self) {
        if let Some(mut p) = self.proc.take() {
            p.shutdown();
        }
    }
}
