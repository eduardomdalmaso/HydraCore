//! Stage C real-camera fan-out harness using HydraCore's real MediaSession + CompressedMediaHub.
//! Camera URL is read strictly from env var HYDRA_STAGE_C_URL (never argv / never logged).

use std::collections::HashMap;
use std::env;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use futures_util::StreamExt;
use hydra_engine::media::{CodecKind, MediaSession, Timebase};
use parking_lot::Mutex;
use serde::Serialize;
use url::Url;

#[derive(Debug, Serialize)]
struct ConsumerReport {
    consumer_id: String,
    is_slow: bool,
    frames_received: u64,
    keyframes_received: u64,
    bytes_received: u64,
    discontinuities: u64,
    queue_overflow_drops: u64,
    max_queue_len: usize,
    payload_invalid: u64,
    latency_us_p50: Option<u64>,
    latency_us_p95: Option<u64>,
    latency_us_p99: Option<u64>,
}

#[derive(Debug, Serialize)]
struct StageCReport {
    codec: String,
    fast_consumers: usize,
    slow_consumer: bool,
    warmup_sec: f64,
    measure_sec: f64,
    decoder_active: bool,
    frames_published: u64,
    upstream_bytes: u64,
    downstream_bytes_total: u64,
    fanout_ratio: f64,
    upstream_reconnects: u64,
    total_hub_drops: u64,
    fast_drops_total: u64,
    slow_drops_total: u64,
    consumers: Vec<ConsumerReport>,
}

fn pct(vals: &mut [u64], p: f64) -> Option<u64> {
    if vals.is_empty() {
        return None;
    }
    vals.sort_unstable();
    let idx = ((vals.len() - 1) as f64 * (p / 100.0)).round() as usize;
    Some(vals[idx.min(vals.len() - 1)])
}

fn valid_annexb(data: &[u8]) -> bool {
    data.len() >= 5 && (data.starts_with(&[0, 0, 0, 1]) || data.starts_with(&[0, 0, 1]))
}

fn parse_arg<T: std::str::FromStr>(args: &[String], flag: &str, default: T) -> T {
    args.windows(2)
        .find(|w| w[0] == flag)
        .and_then(|w| w[1].parse().ok())
        .unwrap_or(default)
}

#[tokio::main(flavor = "multi_thread")]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let args: Vec<String> = env::args().collect();
    let raw_url = env::var("HYDRA_STAGE_C_URL").map_err(|_| "HYDRA_STAGE_C_URL not set")?;
    let codec_str = parse_arg(&args, "--codec", "h264".to_string());
    let fast_n: usize = parse_arg(&args, "--consumers", 1);
    let include_slow = args.iter().any(|a| a == "--slow-consumer");
    let warmup_sec: f64 = parse_arg(&args, "--warmup-sec", 5.0);
    let measure_sec: f64 = parse_arg(&args, "--measure-sec", 30.0);
    let slow_sleep_ms: u64 = parse_arg(&args, "--slow-sleep-ms", 250);
    let fast_cap: usize = parse_arg(&args, "--fast-cap", 64);
    let slow_cap: usize = parse_arg(&args, "--slow-cap", 8);

    let codec = if codec_str.eq_ignore_ascii_case("hevc") || codec_str.eq_ignore_ascii_case("h265") {
        CodecKind::H265
    } else {
        CodecKind::H264
    };

    let mut url = Url::parse(&raw_url)?;
    let mut creds = None;
    if !url.username().is_empty() {
        creds = Some(retina::client::Credentials {
            username: url.username().to_string(),
            password: url.password().unwrap_or("").to_string(),
        });
        let _ = url.set_username("");
        let _ = url.set_password(None);
    }

    let mut opts = retina::client::SessionOptions::default();
    if creds.is_some() {
        opts = opts.creds(creds);
    }

    let mut rtsp = retina::client::Session::describe(url, opts).await?;
    let video_i = rtsp
        .streams()
        .iter()
        .position(|s| s.media() == "video")
        .ok_or("No video stream found")?;
    rtsp.setup(
        video_i,
        retina::client::SetupOptions::default().frame_format(retina::codec::FrameFormat::SIMPLE),
    )
    .await?;
    let playing = rtsp.play(retina::client::PlayOptions::default()).await?;
    let mut demuxed = playing.demuxed()?;

    let session = MediaSession::new("stage_c_src", codec)?;
    let measuring = Arc::new(AtomicBool::new(false));
    let done = Arc::new(AtomicBool::new(false));
    let publish_times = Arc::new(Mutex::new(HashMap::<u64, Instant>::new()));
    let pub_frames = Arc::new(AtomicU64::new(0));
    let upstream_bytes = Arc::new(AtomicU64::new(0));

    let mut handles = Vec::new();
    let total_consumers = fast_n + usize::from(include_slow);
    for idx in 0..total_consumers {
        let is_slow = include_slow && idx == fast_n;
        let cid = if is_slow {
            "slow_0".to_string()
        } else {
            format!("fast_{}", idx)
        };
        let cap = if is_slow { slow_cap } else { fast_cap };
        let sub = session.subscribe_compressed(cid.clone(), cap);
        let measuring_c = Arc::clone(&measuring);
        let done_c = Arc::clone(&done);
        let ptimes = Arc::clone(&publish_times);
        let handle = tokio::spawn(async move {
            let mut frames = 0u64;
            let mut keyframes = 0u64;
            let mut bytes = 0u64;
            let mut disc = 0u64;
            let mut invalid = 0u64;
            let mut max_q = 0usize;
            let mut lats = Vec::<u64>::with_capacity(2048);

            loop {
                if done_c.load(Ordering::Relaxed) {
                    break;
                }
                let pkt = match tokio::time::timeout(Duration::from_millis(200), sub.recv()).await {
                    Ok(p) => p,
                    Err(_) => continue,
                };
                let qlen = sub.stats().queued_packets;
                if qlen > max_q {
                    max_q = qlen;
                }
                if measuring_c.load(Ordering::Acquire) {
                    frames += 1;
                    bytes += pkt.data.len() as u64;
                    if pkt.is_keyframe {
                        keyframes += 1;
                    }
                    if pkt.discontinuity {
                        disc += 1;
                    }
                    if !valid_annexb(&pkt.data) {
                        invalid += 1;
                    }
                    if let Some(t0) = ptimes.lock().get(&pkt.sequence).copied() {
                        lats.push(t0.elapsed().as_micros() as u64);
                    }
                }
                if is_slow {
                    tokio::time::sleep(Duration::from_millis(slow_sleep_ms)).await;
                }
            }
            let st = sub.stats();
            ConsumerReport {
                consumer_id: cid,
                is_slow,
                frames_received: frames,
                keyframes_received: keyframes,
                bytes_received: bytes,
                discontinuities: disc,
                queue_overflow_drops: st.dropped_packets,
                max_queue_len: max_q,
                payload_invalid: invalid,
                latency_us_p50: pct(&mut lats, 50.0),
                latency_us_p95: pct(&mut lats, 95.0),
                latency_us_p99: pct(&mut lats, 99.0),
            }
        });
        handles.push(handle);
    }

    let t_start = Instant::now();
    let t_warm = t_start + Duration::from_secs_f64(warmup_sec);
    let t_end = t_warm + Duration::from_secs_f64(measure_sec);
    let mut started = false;
    let mut synthetic_pts = 0i64;
    let mut seq_hint = 0u64;

    loop {
        let now = Instant::now();
        if now >= t_end {
            break;
        }
        if now >= t_warm && !measuring.load(Ordering::Relaxed) {
            measuring.store(true, Ordering::Release);
            eprintln!("STAGE_C_MEASURE_START");
        }

        let item = tokio::time::timeout(Duration::from_secs(3), demuxed.next()).await;
        let Some(item_res) = (match item {
            Ok(opt) => opt,
            Err(_) => continue,
        }) else {
            break;
        };
        if let Ok(retina::codec::CodecItem::VideoFrame(frame)) = item_res {
            if !started {
                if !frame.is_random_access_point() {
                    continue;
                }
                started = true;
            }
            let data = frame.data();
            let before = session.snapshot().hub.published_packets;
            let t_pub = Instant::now();
            if session
                .push_video_unit(data, false, synthetic_pts, synthetic_pts, 3_000, Timebase::RTP_90KHZ)
                .unwrap_or(false)
            {
                synthetic_pts += 3_000;
                let after = session.snapshot().hub.published_packets;
                if after > before {
                    seq_hint += 1;
                    let mut map = publish_times.lock();
                    if map.len() > 512 {
                        map.clear();
                    }
                    map.insert(seq_hint, t_pub);
                }
                if measuring.load(Ordering::Relaxed) {
                    pub_frames.fetch_add(1, Ordering::Relaxed);
                    upstream_bytes.fetch_add(data.len() as u64, Ordering::Relaxed);
                }
            }
        }
    }

    measuring.store(false, Ordering::Release);
    done.store(true, Ordering::Release);
    let hub_snap = session.snapshot();

    let mut reports = Vec::with_capacity(handles.len());
    for h in handles {
        if let Ok(r) = h.await {
            reports.push(r);
        }
    }
    let downstream_total: u64 = reports.iter().map(|r| r.bytes_received).sum();
    let up_b = upstream_bytes.load(Ordering::Relaxed);
    let fast_drops: u64 = reports.iter().filter(|r| !r.is_slow).map(|r| r.queue_overflow_drops).sum();
    let slow_drops: u64 = reports.iter().filter(|r| r.is_slow).map(|r| r.queue_overflow_drops).sum();

    let out = StageCReport {
        codec: codec_str,
        fast_consumers: fast_n,
        slow_consumer: include_slow,
        warmup_sec,
        measure_sec,
        decoder_active: hub_snap.decoder_active,
        frames_published: pub_frames.load(Ordering::Relaxed),
        upstream_bytes: up_b,
        downstream_bytes_total: downstream_total,
        fanout_ratio: if up_b > 0 { downstream_total as f64 / up_b as f64 } else { 0.0 },
        upstream_reconnects: hub_snap.hub.reconnect_count,
        total_hub_drops: fast_drops + slow_drops,
        fast_drops_total: fast_drops,
        slow_drops_total: slow_drops,
        consumers: reports,
    };
    println!("{}", serde_json::to_string(&out)?);
    Ok(())
}
