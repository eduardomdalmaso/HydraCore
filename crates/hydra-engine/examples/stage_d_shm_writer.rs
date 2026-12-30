//! Stage D SHM v2 writer harness: exercises real HydraFrameManager + MockDecoder + SHM v2.
//! Stamps every decoded frame with a deterministic 4-byte sequence + 4-byte CRC32 so Python
//! readers can verify integrity cross-process. Emits one JSON summary line on exit.

use std::env;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use hydra_engine::codecs::mock_decoder::MockDecoder;
use hydra_engine::frame::HydraFrameManager;
use hydra_engine::media::types::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, PixelFormat, Timebase};
use serde::Serialize;

#[derive(Debug, Serialize)]
struct WriterReport {
    shm_key: String,
    width: u32,
    height: u32,
    generation: u32,
    registered_consumers: usize,
    decoder_instances: u64,
    decoded_frames: u64,
    published_frames: u64,
    writer_dropped_frames: u64,
    epoch_switches: u64,
    decode_latency_us_p50: Option<u64>,
    decode_latency_us_p95: Option<u64>,
    decode_latency_us_p99: Option<u64>,
}

fn crc32(bytes: &[u8]) -> u32 {
    let mut crc: u32 = 0xFFFF_FFFF;
    for &b in bytes {
        crc ^= b as u32;
        for _ in 0..8 {
            let mask = (crc & 1).wrapping_neg();
            crc = (crc >> 1) ^ (0xEDB8_8320 & mask);
        }
    }
    !crc
}

fn stamp_frame(buf: &mut [u8], seq: u32) {
    let n = buf.len();
    if n < 16 {
        return;
    }
    buf[0..4].copy_from_slice(&seq.to_le_bytes());
    let fill = (seq & 0xFF) as u8;
    for b in &mut buf[4..n - 4] {
        *b = fill;
    }
    let sum = crc32(&buf[0..n - 4]);
    buf[n - 4..n].copy_from_slice(&sum.to_le_bytes());
}

fn pct(vals: &mut [u64], p: f64) -> Option<u64> {
    if vals.is_empty() {
        return None;
    }
    vals.sort_unstable();
    let idx = ((vals.len() - 1) as f64 * (p / 100.0)).round() as usize;
    Some(vals[idx.min(vals.len() - 1)])
}

fn parse_arg<T: std::str::FromStr>(args: &[String], flag: &str, default: T) -> T {
    args.windows(2)
        .find(|w| w[0] == flag)
        .and_then(|w| w[1].parse().ok())
        .unwrap_or(default)
}

fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let args: Vec<String> = env::args().collect();
    let source_id = parse_arg(&args, "--source-id", "stage_d_cam".to_string());
    let consumers: usize = parse_arg(&args, "--consumers", 1);
    let width: u32 = parse_arg(&args, "--width", 320);
    let height: u32 = parse_arg(&args, "--height", 180);
    let fps: u64 = parse_arg(&args, "--fps", 15).max(1);
    let duration_sec: f64 = parse_arg(&args, "--duration-sec", 10.0);
    let switch_epoch_at_sec: f64 = parse_arg(&args, "--switch-epoch-at-sec", 0.0);

    let decoder_instances = Arc::new(AtomicU64::new(0));
    let dec_counter = Arc::clone(&decoder_instances);
    let mgr = HydraFrameManager::new(
        Duration::from_secs(2),
        Arc::new(move || {
            dec_counter.fetch_add(1, Ordering::Relaxed);
            Box::new(MockDecoder::new())
        }),
    );

    let mut handles = Vec::with_capacity(consumers);
    for i in 0..consumers {
        let h = mgr.register_consumer(
            &source_id,
            CodecKind::H264,
            PixelFormat::Rgb24,
            width,
            height,
            vec![],
            &format!("c_{}", i),
        )?;
        handles.push(h);
    }
    let key = handles[0].key.clone();
    let shm_key = handles[0].shm_key.clone();
    let generation = handles[0].generation;
    eprintln!("STAGE_D_READY:{}", shm_key);

    let running = Arc::new(AtomicBool::new(true));
    let r = Arc::clone(&running);
    #[cfg(unix)]
    {
        let _ = signal_hook::flag::register(signal_hook::consts::SIGTERM, Arc::clone(&r));
        let _ = signal_hook::flag::register(signal_hook::consts::SIGINT, r);
    }
    #[cfg(not(unix))]
    {
        let _ = r;
    }

    let frame_period = Duration::from_nanos(1_000_000_000 / fps);
    let start = Instant::now();
    let deadline = start + Duration::from_secs_f64(duration_sec);
    let mut seq: u32 = 0;
    let mut epoch: u64 = 1;
    let mut epoch_switches: u64 = 0;
    let mut switched = false;
    let mut pending_discontinuity = false;
    let mut lats = Vec::<u64>::with_capacity(512);
    let mut payload = vec![0u8; (width * height * 3) as usize];

    while running.load(Ordering::Relaxed) && Instant::now() < deadline {
        let tick = Instant::now();
        seq += 1;
        if switch_epoch_at_sec > 0.0 && !switched && start.elapsed().as_secs_f64() >= switch_epoch_at_sec {
            switched = true;
            epoch += 1;
            epoch_switches += 1;
            pending_discontinuity = true;
        }
        stamp_frame(&mut payload, seq);

        let is_keyframe = seq % 15 == 1;
        let emit_disc = pending_discontinuity && is_keyframe;
        if emit_disc {
            pending_discontinuity = false;
        }

        let pkt = CompressedPacket {
            source_id: Arc::from(source_id.as_str()),
            track_kind: MediaTrackKind::Video,
            codec: CodecKind::H264,
            payload_format: PayloadFormat::AnnexB,
            codec_config: None,
            pts: (seq as i64) * 6_000,
            dts: (seq as i64) * 6_000,
            duration: 6_000,
            timebase: Timebase::RTP_90KHZ,
            timestamp_us: start.elapsed().as_micros() as u64,
            is_keyframe,
            is_corrupted: false,
            sequence: seq as u64,
            stream_epoch: epoch,
            discontinuity: emit_disc,
            data: Arc::from(payload.as_slice()),
        };
        let t0 = Instant::now();
        let _ = mgr.push_packet(&key, generation, &pkt);
        lats.push(t0.elapsed().as_micros() as u64);

        let elapsed = tick.elapsed();
        if elapsed < frame_period {
            std::thread::sleep(frame_period - elapsed);
        }
    }

    let snap = mgr.metrics(&key);
    let decoded = snap.as_ref().map(|s| s.decoded_frames).unwrap_or(0);
    let dropped = snap.as_ref().map(|s| s.writer_dropped_frames).unwrap_or(0);
    let report = WriterReport {
        shm_key,
        width,
        height,
        generation,
        registered_consumers: consumers,
        decoder_instances: decoder_instances.load(Ordering::Relaxed),
        decoded_frames: decoded,
        published_frames: decoded.saturating_sub(dropped),
        writer_dropped_frames: dropped,
        epoch_switches,
        decode_latency_us_p50: pct(&mut lats, 50.0),
        decode_latency_us_p95: pct(&mut lats, 95.0),
        decode_latency_us_p99: pct(&mut lats, 99.0),
    };
    println!("{}", serde_json::to_string(&report)?);
    Ok(())
}
