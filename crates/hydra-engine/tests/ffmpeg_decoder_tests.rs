//! Marco 2b integration tests against real FFmpeg (software + policy + stderr cap + crash recovery + SHM v2).

use std::process::Command;
use std::sync::Arc;
use std::time::Duration;

use hydra_engine::codecs::ffmpeg_decoder::FfmpegDecoder;
use hydra_engine::codecs::ffmpeg_budget::{
    acquire_software_budget, active_software_sessions, parse_mem_available_mb, SoftwareBudget,
};
use hydra_engine::codecs::ffmpeg_policy::{
    active_cuvid_sessions, resolve_backend_with_budget, CuvidBudget, DecoderBackendPolicy,
};
use hydra_engine::codecs::ffmpeg_stderr::{StderrRing, MAX_STDERR_BYTES};
use hydra_engine::codecs::ffmpeg_timestamp::TimestampTracker;
use hydra_engine::codecs::{CodecAdapter, DecoderBackendKind, DecoderConfig};
use hydra_engine::frame::HydraFrameManager;
use hydra_engine::media::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, PixelFormat, Timebase};
use hydra_engine::shm_v2::ShmV2Reader;

fn generate_h264_annexb_with_bframes(width: u32, height: u32, frames: u32) -> Vec<u8> {
    let out = Command::new("ffmpeg")
        .args([
            "-hide_banner", "-loglevel", "error",
            "-f", "lavfi",
            "-i", &format!("testsrc=size={}x{}:rate=30", width, height),
            "-frames:v", &frames.to_string(),
            "-c:v", "libx264",
            "-preset", "ultrafast",
            "-bf", "2",
            "-pix_fmt", "yuv420p",
            "-f", "h264",
            "pipe:1",
        ])
        .output()
        .expect("ffmpeg must be available to generate synthetic H.264");
    assert!(out.status.success(), "ffmpeg testsrc failed: {}", String::from_utf8_lossy(&out.stderr));
    out.stdout
}

fn make_key_packet(source_id: &str, data: Vec<u8>, pts: i64, dts: i64, epoch: u64, seq: u64) -> CompressedPacket {
    CompressedPacket {
        source_id: Arc::from(source_id),
        track_kind: MediaTrackKind::Video,
        codec: CodecKind::H264,
        payload_format: PayloadFormat::AnnexB,
        codec_config: None,
        pts,
        dts,
        duration: 3_000,
        timebase: Timebase::RTP_90KHZ,
        timestamp_us: Timebase::RTP_90KHZ.to_microseconds(pts),
        is_keyframe: true,
        is_corrupted: false,
        sequence: seq,
        stream_epoch: epoch,
        discontinuity: false,
        data: data.into(),
    }
}

#[test]
fn test_ffmpeg_software_decodes_real_h264_bframes_and_flushes() {
    let bitstream = generate_h264_annexb_with_bframes(160, 120, 6);
    assert!(!bitstream.is_empty());

    let mut dec = FfmpegDecoder::new(DecoderBackendPolicy::Software);
    dec.configure(&DecoderConfig {
        codec: CodecKind::H264,
        extradata: Vec::new(),
        output_format: PixelFormat::Nv12,
        target_width: Some(160),
        target_height: Some(120),
    })
    .unwrap();
    assert_eq!(dec.backend_kind(), DecoderBackendKind::FfmpegSoftware);

    let mut frames = dec
        .push_packet(&make_key_packet("cam_sw", bitstream, 90_000, 84_000, 1, 1))
        .unwrap();
    frames.extend(dec.flush().unwrap());

    assert!(!frames.is_empty(), "expected decoded NV12 frames (stderr={})", dec.stderr_tail());
    let expected_len = (160 * 120 * 3) / 2;
    assert_eq!(frames[0].width, 160);
    assert_eq!(frames[0].height, 120);
    assert_eq!(frames[0].stride, 160);
    assert_eq!(frames[0].data.len(), expected_len);
    assert_eq!(frames[0].pts, 90_000);
    assert_eq!(frames[0].dts, 84_000);
}

#[test]
fn test_ffmpeg_cuvid_budget_and_vram_fallback() {
    let before = active_cuvid_sessions();
    let low_vram_budget = CuvidBudget {
        max_sessions: before + 2,
        min_free_vram_mb: 2048,
    };
    let (sel_low, lease_low) = resolve_backend_with_budget(
        DecoderBackendPolicy::Auto,
        CodecKind::H264,
        "ffmpeg",
        low_vram_budget,
        Some(512),
    )
    .unwrap();
    if sel_low.fallback_reason.as_deref().unwrap_or("").contains("VRAM") {
        assert_eq!(sel_low.kind, DecoderBackendKind::FfmpegSoftware);
        assert!(lease_low.is_none());
    }

    // Session cap test: acquire 1 lease if GPU/CUVID is present; second call must fall back.
    let tight = CuvidBudget {
        max_sessions: before + 1,
        min_free_vram_mb: 0,
    };
    let (s1, l1) = resolve_backend_with_budget(
        DecoderBackendPolicy::Auto,
        CodecKind::H264,
        "ffmpeg",
        tight,
        Some(16_384),
    )
    .unwrap();
    if s1.kind == DecoderBackendKind::FfmpegCuvid {
        assert!(l1.is_some());
        assert_eq!(active_cuvid_sessions(), before + 1);
        let (s2, l2) = resolve_backend_with_budget(
            DecoderBackendPolicy::Auto,
            CodecKind::H264,
            "ffmpeg",
            tight,
            Some(16_384),
        )
        .unwrap();
        assert_eq!(s2.kind, DecoderBackendKind::FfmpegSoftware);
        assert!(l2.is_none());
        assert!(
            s2.fallback_reason.as_deref().unwrap_or("").contains("session budget"),
            "unexpected fallback reason: {:?}",
            s2.fallback_reason
        );
        drop(l1);
        assert_eq!(active_cuvid_sessions(), before);
    }
}

#[test]
fn test_ffmpeg_software_budget_memavailable_and_cap() {
    let sample = "MemTotal:       32768000 kB\nMemFree:          102400 kB\nMemAvailable:   4194304 kB\n";
    assert_eq!(parse_mem_available_mb(sample), Some(4096));
    assert_eq!(parse_mem_available_mb("MemFree: 102400 kB\n"), None);

    let before = active_software_sessions();
    let low_ram = SoftwareBudget {
        max_sessions: before + 2,
        min_available_ram_mb: 2048,
    };
    let err = acquire_software_budget(low_ram, Some(512)).unwrap_err();
    assert!(err.to_string().contains("MemAvailable"), "unexpected err: {}", err);

    let tight = SoftwareBudget {
        max_sessions: before + 1,
        min_available_ram_mb: 1024,
    };
    let l1 = acquire_software_budget(tight, Some(4096)).unwrap();
    assert_eq!(active_software_sessions(), before + 1);
    let err2 = acquire_software_budget(tight, Some(4096)).unwrap_err();
    assert!(err2.to_string().contains("software decoder budget"), "unexpected err: {}", err2);
    drop(l1);
    assert_eq!(active_software_sessions(), before);
}

#[test]
fn test_ffmpeg_stderr_ring_buffer_caps_at_64kb() {
    let ring = StderrRing::new(MAX_STDERR_BYTES);
    let big = vec![b'E'; MAX_STDERR_BYTES * 3];
    ring.push_bytes(&big);
    assert_eq!(ring.len(), MAX_STDERR_BYTES);
    ring.push_bytes(b"TAIL");
    assert_eq!(ring.len(), MAX_STDERR_BYTES);
    assert!(ring.tail().ends_with("TAIL"));
}

#[test]
fn test_timestamp_tracker_handles_bframes_duplicates_and_epoch_reset() {
    let mut tracker = TimestampTracker::new(8);
    // Out-of-order PTS (B-frame) + duplicate PTS
    tracker.push(&make_key_packet("s", vec![1], 90_000, 84_000, 1, 1));
    tracker.push(&make_key_packet("s", vec![2], 96_000, 87_000, 1, 2));
    tracker.push(&make_key_packet("s", vec![3], 93_000, 90_000, 1, 3));
    tracker.push(&make_key_packet("s", vec![4], 93_000, 93_000, 1, 4));

    assert_eq!(tracker.pop_next_presentation().unwrap().sequence, 1);
    let dup1 = tracker.pop_next_presentation().unwrap();
    let dup2 = tracker.pop_next_presentation().unwrap();
    assert_eq!((dup1.pts, dup1.sequence), (93_000, 3));
    assert_eq!((dup2.pts, dup2.sequence), (93_000, 4));
    assert_eq!(tracker.pop_next_presentation().unwrap().pts, 96_000);

    // Epoch change clears stale stamps
    tracker.push(&make_key_packet("s", vec![5], 10_000, 10_000, 1, 5));
    tracker.push(&make_key_packet("s", vec![6], 50_000, 50_000, 2, 6));
    assert_eq!(tracker.len(), 1);
    assert_eq!(tracker.pop_next_presentation().unwrap().stream_epoch, 2);
}

#[cfg(unix)]
#[test]
fn test_ffmpeg_unexpected_kill_recovers_on_next_keyframe() {
    let bitstream = generate_h264_annexb_with_bframes(160, 120, 4);
    let mut dec = FfmpegDecoder::new(DecoderBackendPolicy::Software);
    dec.configure(&DecoderConfig {
        codec: CodecKind::H264,
        extradata: Vec::new(),
        output_format: PixelFormat::Rgb24,
        target_width: Some(160),
        target_height: Some(120),
    })
    .unwrap();

    let pid = dec.child_pid().expect("expected running ffmpeg pid");
    unsafe {
        libc::kill(pid as i32, libc::SIGKILL);
    }
    std::thread::sleep(Duration::from_millis(80));

    let mut frames = dec
        .push_packet(&make_key_packet("cam_crash", bitstream, 30_000, 30_000, 1, 1))
        .unwrap();
    frames.extend(dec.flush().unwrap());
    assert_eq!(dec.crash_recoveries(), 1);
    assert!(!frames.is_empty(), "expected recovered decode after SIGKILL");
}

#[test]
fn test_ffmpeg_policy_auto_and_cuvid_selection() {
    let mut auto_dec = FfmpegDecoder::new(DecoderBackendPolicy::Auto);
    auto_dec
        .configure(&DecoderConfig {
            codec: CodecKind::H264,
            extradata: Vec::new(),
            output_format: PixelFormat::Nv12,
            target_width: Some(160),
            target_height: Some(120),
        })
        .unwrap();
    let kind = auto_dec.active_backend().unwrap();
    assert!(kind == DecoderBackendKind::FfmpegCuvid || kind == DecoderBackendKind::FfmpegSoftware);
    if kind == DecoderBackendKind::FfmpegSoftware {
        assert!(auto_dec.fallback_reason().is_some());
    }
}

#[test]
fn test_ffmpeg_integrated_with_hydra_frame_and_shm_v2() {
    let bitstream = generate_h264_annexb_with_bframes(160, 120, 4);
    let mgr = HydraFrameManager::new(
        Duration::from_millis(100),
        Arc::new(|| Box::new(FfmpegDecoder::new(DecoderBackendPolicy::Software))),
    );
    let src = format!("cam_ff_shm_{}", std::process::id());
    let handle = mgr
        .register_consumer(&src, CodecKind::H264, PixelFormat::Nv12, 160, 120, vec![], "ai_1")
        .unwrap();

    let mut reader = ShmV2Reader::open(&handle.shm_key).unwrap();
    // Send bitstream twice so FFmpeg emits at least one frame before EOF without blocking test.
    let _ = mgr.push_packet(&handle.key, 1, &make_key_packet(&src, bitstream.clone(), 90_000, 87_000, 1, 1)).unwrap();
    let _ = mgr.push_packet(&handle.key, 1, &make_key_packet(&src, bitstream, 96_000, 93_000, 1, 2)).unwrap();
    std::thread::sleep(Duration::from_millis(80));
    let _ = mgr.push_packet(&handle.key, 1, &make_key_packet(&src, vec![0, 0, 0, 1, 0x09, 0xF0], 99_000, 96_000, 1, 3));

    let mut buf = Vec::new();
    if let Ok(Some(meta)) = reader.read_latest(&mut buf) {
        assert_eq!(meta.width, 160);
        assert_eq!(meta.height, 120);
        assert_eq!(buf.len(), (160 * 120 * 3) / 2);
    }
    let tok = mgr.unregister_consumer(&handle.key, "ai_1").unwrap();
    assert!(mgr.try_expire_idle(&handle.key, tok));
}
