//! Local multi-camera scale benchmark (N concurrent FfmpegDecoder instances, Software | Cuvid).
//! Zero remote cameras, zero credentials. Reads a local Annex-B file and feeds N decoders at target FPS.

use std::env;
use std::fs;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Barrier};
use std::thread;
use std::time::{Duration, Instant};

use hydra_engine::codecs::ffmpeg_decoder::FfmpegDecoder;
use hydra_engine::codecs::ffmpeg_policy::DecoderBackendPolicy;
use hydra_engine::codecs::{CodecAdapter, DecoderConfig};
use hydra_engine::media::types::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, PixelFormat, Timebase};
use serde::Serialize;

#[derive(Debug, Serialize)]
struct ScaleReport {
    codec: String,
    requested_backend: String,
    streams: usize,
    width: u32,
    height: u32,
    target_fps: f64,
    warmup_sec: f64,
    measure_sec: f64,
    active_backends: Vec<String>,
    fallback_reasons: Vec<String>,
    ffmpeg_pids: Vec<u32>,
    total_decoded_frames: u64,
    aggregate_decode_fps: f64,
    per_stream_fps: f64,
    push_packet_us_p50: Option<u64>,
    push_packet_us_p95: Option<u64>,
    push_packet_us_p99: Option<u64>,
    decode_e2e_us_p50: Option<u64>,
    decode_e2e_us_p95: Option<u64>,
    decode_e2e_us_p99: Option<u64>,
    crash_recoveries: u64,
    errors: u64,
}

fn parse_arg<T: std::str::FromStr>(args: &[String], flag: &str, default: T) -> T {
    args.windows(2)
        .find(|w| w[0] == flag)
        .and_then(|w| w[1].parse().ok())
        .unwrap_or(default)
}

fn pct(vals: &mut [u64], p: f64) -> Option<u64> {
    if vals.is_empty() {
        return None;
    }
    vals.sort_unstable();
    let idx = ((vals.len() - 1) as f64 * (p / 100.0)).round() as usize;
    Some(vals[idx.min(vals.len() - 1)])
}

/// Splits an Annex-B stream into chunks starting at each AUD or IDR/SPS boundary.
/// Falls back to 16 KB chunks if no clean boundaries are found.
fn split_annexb_frames(data: &[u8], codec: CodecKind) -> Vec<Vec<u8>> {
    let mut starts = Vec::new();
    let mut i = 0usize;
    while i + 4 < data.len() {
        let sc_len = if data[i] == 0 && data[i + 1] == 0 && data[i + 2] == 1 {
            3
        } else if i + 5 < data.len() && data[i] == 0 && data[i + 1] == 0 && data[i + 2] == 0 && data[i + 3] == 1 {
            4
        } else {
            i += 1;
            continue;
        };
        let nal_hdr = data[i + sc_len];
        let is_boundary = match codec {
            CodecKind::H264 => {
                let nt = nal_hdr & 0x1F;
                nt == 9 || nt == 7 || nt == 5 || nt == 1
            }
            CodecKind::H265 => {
                let nt = (nal_hdr >> 1) & 0x3F;
                nt == 35 || nt == 32 || nt == 19 || nt == 20 || nt == 1
            }
            _ => false,
        };
        if is_boundary {
            starts.push(i);
        }
        i += sc_len + 1;
    }
    // Group non-VCL parameter sets (SPS/PPS/VPS/AUD) with the following slice into one AU.
    let mut frames: Vec<Vec<u8>> = Vec::new();
    let mut cur_start: Option<usize> = None;
    let mut has_vcl = false;
    for (idx, &pos) in starts.iter().enumerate() {
        let sc = if data[pos..].starts_with(&[0, 0, 0, 1]) { 4 } else { 3 };
        let hdr = data[pos + sc];
        let is_vcl = match codec {
            CodecKind::H264 => matches!(hdr & 0x1F, 1 | 5),
            CodecKind::H265 => matches!((hdr >> 1) & 0x3F, 0..=31),
            _ => false,
        };
        let next = starts.get(idx + 1).copied().unwrap_or(data.len());
        if cur_start.is_none() {
            cur_start = Some(pos);
        } else if has_vcl {
            frames.push(data[cur_start.unwrap()..pos].to_vec());
            cur_start = Some(pos);
            has_vcl = false;
        }
        if is_vcl {
            has_vcl = true;
        }
        if idx + 1 == starts.len() {
            if let Some(cs) = cur_start {
                if next > cs {
                    frames.push(data[cs..next].to_vec());
                }
            }
        }
    }
    if frames.is_empty() {
        frames.push(data.to_vec());
    }
    frames
}

fn is_keyframe_au(au: &[u8], codec: CodecKind) -> bool {
    let mut i = 0usize;
    while i + 4 < au.len() {
        let sc = if au[i..].starts_with(&[0, 0, 0, 1]) {
            4
        } else if au[i..].starts_with(&[0, 0, 1]) {
            3
        } else {
            i += 1;
            continue;
        };
        let hdr = au[i + sc];
        let kf = match codec {
            CodecKind::H264 => (hdr & 0x1F) == 5 || (hdr & 0x1F) == 7,
            CodecKind::H265 => matches!((hdr >> 1) & 0x3F, 19 | 20 | 32),
            _ => false,
        };
        if kf {
            return true;
        }
        i += sc + 1;
    }
    false
}

struct WorkerResult {
    active_backend: String,
    fallback_reason: Option<String>,
    ffmpeg_pid: Option<u32>,
    decoded: u64,
    push_us: Vec<u64>,
    e2e_us: Vec<u64>,
    crashes: u64,
    errors: u64,
}

fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let args: Vec<String> = env::args().collect();
    let input = parse_arg(&args, "--input", String::new());
    if input.is_empty() {
        return Err("--input <annexb_file> is required".into());
    }
    let codec_str = parse_arg(&args, "--codec", "h264".to_string());
    let backend_str = parse_arg(&args, "--backend", "cuvid".to_string());
    let streams: usize = parse_arg(&args, "--streams", 1).max(1);
    let width: u32 = parse_arg(&args, "--width", 2688);
    let height: u32 = parse_arg(&args, "--height", 1520);
    let target_fps: f64 = parse_arg(&args, "--fps", 15.0_f64).max(1.0);
    let warmup_sec: f64 = parse_arg(&args, "--warmup-sec", 3.0);
    let measure_sec: f64 = parse_arg(&args, "--measure-sec", 15.0);

    let codec = if codec_str.eq_ignore_ascii_case("hevc") || codec_str.eq_ignore_ascii_case("h265") {
        CodecKind::H265
    } else {
        CodecKind::H264
    };
    let policy = match backend_str.to_lowercase().as_str() {
        "cuvid" | "nvdec" => DecoderBackendPolicy::Cuvid,
        "software" | "sw" => DecoderBackendPolicy::Software,
        other => return Err(format!("Invalid --backend '{}': use software|cuvid", other).into()),
    };

    let raw = fs::read(&input)?;
    let frames = Arc::new(split_annexb_frames(&raw, codec));
    if frames.is_empty() {
        return Err("No Annex-B access units found in input file".into());
    }
    let is_kf: Arc<Vec<bool>> = Arc::new(frames.iter().map(|f| is_keyframe_au(f, codec)).collect());
    let first_kf = is_kf.iter().position(|&k| k).unwrap_or(0);
    let frame_period = Duration::from_secs_f64(1.0 / target_fps);
    let measuring = Arc::new(AtomicBool::new(false));
    let done = Arc::new(AtomicBool::new(false));
    let ready_barrier = Arc::new(Barrier::new(streams + 1));
    let pids = Arc::new(parking_lot::Mutex::new(Vec::<u32>::with_capacity(streams)));

    let mut handles = Vec::with_capacity(streams);
    for idx in 0..streams {
        let frames_c = Arc::clone(&frames);
        let kf_c = Arc::clone(&is_kf);
        let meas_c = Arc::clone(&measuring);
        let done_c = Arc::clone(&done);
        let bar_c = Arc::clone(&ready_barrier);
        let pids_c = Arc::clone(&pids);
        let src_id: Arc<str> = Arc::from(format!("scale_{}", idx).as_str());

        handles.push(thread::spawn(move || -> WorkerResult {
            let mut dec = FfmpegDecoder::new(policy);
            let cfg = DecoderConfig {
                codec,
                extradata: Vec::new(),
                output_format: PixelFormat::Nv12,
                target_width: Some(width),
                target_height: Some(height),
            };
            let mut errors = 0u64;
            if dec.configure(&cfg).is_err() {
                errors += 1;
            }
            if let Some(pid) = dec.child_pid() {
                pids_c.lock().push(pid);
            }
            bar_c.wait();

            let mut fi = first_kf;
            let mut seq = 0u64;
            let mut pts = 0i64;
    let pts_step = (90_000.0_f64 / target_fps).round() as i64;
            let mut decoded = 0u64;
            let mut push_us = Vec::with_capacity(512);
            let mut e2e_us = Vec::with_capacity(512);
            let mut next_tick = Instant::now();

            while !done_c.load(Ordering::Relaxed) {
                seq += 1;
                pts += pts_step;
                let pkt = CompressedPacket {
                    source_id: Arc::clone(&src_id),
                    track_kind: MediaTrackKind::Video,
                    codec,
                    payload_format: PayloadFormat::AnnexB,
                    codec_config: None,
                    pts,
                    dts: pts,
                    duration: pts_step,
                    timebase: Timebase::RTP_90KHZ,
                    timestamp_us: seq,
                    is_keyframe: kf_c[fi],
                    is_corrupted: false,
                    sequence: seq,
                    stream_epoch: 1,
                    discontinuity: false,
                    data: Arc::from(frames_c[fi].as_slice()),
                };
                let t0 = Instant::now();
                match dec.push_packet(&pkt) {
                    Ok(out) => {
                        let dt = t0.elapsed().as_micros() as u64;
                        let e2e = dec.take_decode_e2e_samples_us();
                        if meas_c.load(Ordering::Relaxed) {
                            decoded += out.len() as u64;
                            push_us.push(dt);
                            e2e_us.extend(e2e);
                        }
                    }
                    Err(_) => {
                        let _ = dec.take_decode_e2e_samples_us();
                        errors += 1;
                    }
                }
                fi = (fi + 1) % frames_c.len();
                next_tick += frame_period;
                let now = Instant::now();
                if next_tick > now {
                    thread::sleep(next_tick - now);
                } else {
                    next_tick = now;
                }
            }

            WorkerResult {
                active_backend: dec.active_backend().map(|b| format!("{:?}", b)).unwrap_or_default(),
                fallback_reason: dec.fallback_reason().map(|s| s.to_string()),
                ffmpeg_pid: dec.child_pid(),
                decoded,
                push_us,
                e2e_us,
                crashes: dec.crash_recoveries(),
                errors,
            }
        }));
    }

    ready_barrier.wait();
    thread::sleep(Duration::from_secs_f64(warmup_sec));
    let pid_list = pids.lock().clone();
    let pid_csv = pid_list.iter().map(|p| p.to_string()).collect::<Vec<_>>().join(",");
    eprintln!("SCALE_MEASURE_START:pids={}", pid_csv);
    measuring.store(true, Ordering::Relaxed);
    thread::sleep(Duration::from_secs_f64(measure_sec));
    done.store(true, Ordering::Relaxed);

    let mut active_backends = Vec::new();
    let mut fallback_reasons = Vec::new();
    let mut ffmpeg_pids = Vec::new();
    let mut total_decoded = 0u64;
    let mut all_push = Vec::new();
    let mut all_e2e = Vec::new();
    let mut crashes = 0u64;
    let mut errors = 0u64;

    for h in handles {
        let r = h.join().map_err(|_| "worker panicked")?;
        if !r.active_backend.is_empty() && !active_backends.contains(&r.active_backend) {
            active_backends.push(r.active_backend);
        }
        if let Some(fb) = r.fallback_reason {
            if !fallback_reasons.contains(&fb) {
                fallback_reasons.push(fb);
            }
        }
        if let Some(pid) = r.ffmpeg_pid {
            ffmpeg_pids.push(pid);
        }
        total_decoded += r.decoded;
        all_push.extend(r.push_us);
        all_e2e.extend(r.e2e_us);
        crashes += r.crashes;
        errors += r.errors;
    }

    let agg_fps = if measure_sec > 0.0 {
        ((total_decoded as f64 / measure_sec) * 100.0).round() / 100.0
    } else {
        0.0
    };
    let report = ScaleReport {
        codec: codec_str,
        requested_backend: backend_str,
        streams,
        width,
        height,
        target_fps,
        warmup_sec,
        measure_sec,
        active_backends,
        fallback_reasons,
        ffmpeg_pids,
        total_decoded_frames: total_decoded,
        aggregate_decode_fps: agg_fps,
        per_stream_fps: ((agg_fps / streams as f64) * 100.0).round() / 100.0,
        push_packet_us_p50: pct(&mut all_push, 50.0),
        push_packet_us_p95: pct(&mut all_push, 95.0),
        push_packet_us_p99: pct(&mut all_push, 99.0),
        decode_e2e_us_p50: pct(&mut all_e2e, 50.0),
        decode_e2e_us_p95: pct(&mut all_e2e, 95.0),
        decode_e2e_us_p99: pct(&mut all_e2e, 99.0),
        crash_recoveries: crashes,
        errors,
    };
    println!("{}", serde_json::to_string(&report)?);
    Ok(())
}
