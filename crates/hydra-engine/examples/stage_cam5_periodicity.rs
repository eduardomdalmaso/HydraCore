//! Phase 1 diagnostic example: measures per-frame arrival_delta_ms vs raw RTP timestamp delta
//! (90 kHz clock, RFC 3550) and stall periodicity on a single RTSP/TCP source.
//! URL is read strictly from env var HYDRA_CAM5_URL (never argv / never logged).

use std::env;
use std::time::{Duration, Instant};

use futures_util::StreamExt;
use serde::Serialize;
use url::Url;

const DEFAULT_STALL_THRESHOLD_MS: f64 = 250.0;
const REGULAR_RTP_DELTA_MAX_MS: f64 = 120.0;
const MAX_STALL_EVENTS: usize = 200;

#[derive(Debug, Serialize)]
struct StallEvent {
    t_monotonic_sec: f64,
    arrival_delta_ms: f64,
    rtp_ts_delta_ms: Option<f64>,
    rtp_ts_raw: i64,
    is_keyframe: bool,
    rtp_loss: u16,
    frame_bytes: usize,
    hypothesis: String,
}

#[derive(Debug, Serialize)]
struct PeriodicityReport {
    clock_rate_hz: u32,
    warmup_sec: f64,
    measure_sec: f64,
    stall_threshold_ms: f64,
    connect_ms: f64,
    frames_measured: u64,
    keyframes_measured: u64,
    rtp_loss_events: u64,
    rtp_packets_lost_total: u64,
    rtp_ts_zero_deltas: u64,
    rtp_ts_negative_or_wrap: u64,
    bytes_measured: u64,
    avg_fps: f64,
    arrival_delta_ms_p50: Option<f64>,
    arrival_delta_ms_p95: Option<f64>,
    arrival_delta_ms_p99: Option<f64>,
    arrival_delta_ms_max: Option<f64>,
    rtp_ts_delta_ms_p50: Option<f64>,
    rtp_ts_delta_ms_p95: Option<f64>,
    rtp_ts_delta_ms_p99: Option<f64>,
    rtp_ts_delta_ms_max: Option<f64>,
    stall_count: usize,
    stall_intervals_ms_p50: Option<f64>,
    stall_intervals_ms: Vec<f64>,
    stall_events: Vec<StallEvent>,
    hypothesis_counts: std::collections::BTreeMap<String, usize>,
}

fn pct(vals: &mut [f64], p: f64) -> Option<f64> {
    if vals.is_empty() {
        return None;
    }
    vals.sort_by(|a, b| a.partial_cmp(b).unwrap_or(std::cmp::Ordering::Equal));
    let idx = ((vals.len() - 1) as f64 * (p / 100.0)).round() as usize;
    Some((vals[idx.min(vals.len() - 1)] * 100.0).round() / 100.0)
}

fn classify_hypothesis(arrival_high: bool, rtp_delta_ms: Option<f64>, threshold_ms: f64) -> &'static str {
    match (arrival_high, rtp_delta_ms) {
        (true, Some(d)) if d == 0.0 => "origin_repeat_or_pause",
        (true, Some(d)) if d >= threshold_ms => "origin_irregularity",
        (true, Some(d)) if d <= REGULAR_RTP_DELTA_MAX_MS => "transport_buffer_delay",
        (true, Some(_)) => "mixed_origin_and_transport",
        (true, None) => "rtp_ts_non_monotonic_or_wrap",
        (false, Some(d)) if d >= threshold_ms => "origin_discontinuity_or_drop",
        _ => "regular",
    }
}

fn parse_arg<T: std::str::FromStr>(args: &[String], flag: &str, default: T) -> T {
    args.windows(2)
        .find(|w| w[0] == flag)
        .and_then(|w| w[1].parse().ok())
        .unwrap_or(default)
}

#[tokio::main(flavor = "current_thread")]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let args: Vec<String> = env::args().collect();
    let raw_url = env::var("HYDRA_CAM5_URL").map_err(|_| "HYDRA_CAM5_URL not set")?;
    let warmup_sec: f64 = parse_arg(&args, "--warmup-sec", 10.0);
    let measure_sec: f64 = parse_arg(&args, "--measure-sec", 180.0);
    let stall_threshold_ms: f64 = parse_arg(&args, "--stall-threshold-ms", DEFAULT_STALL_THRESHOLD_MS);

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

    let t_conn = Instant::now();
    let mut rtsp = retina::client::Session::describe(url, opts).await?;
    let video_i = rtsp
        .streams()
        .iter()
        .position(|s| s.media() == "video")
        .ok_or("No video stream found")?;
    let clock_rate_hz = rtsp.streams()[video_i].clock_rate_hz();
    rtsp.setup(
        video_i,
        retina::client::SetupOptions::default().frame_format(retina::codec::FrameFormat::SIMPLE),
    )
    .await?;
    let playing = rtsp.play(retina::client::PlayOptions::default()).await?;
    let mut demuxed = playing.demuxed()?;
    let connect_ms = (t_conn.elapsed().as_secs_f64() * 1000.0 * 100.0).round() / 100.0;

    let t_start = Instant::now();
    let t_warm = t_start + Duration::from_secs_f64(warmup_sec);
    let t_end = t_warm + Duration::from_secs_f64(measure_sec);
    let mut measuring = false;
    let mut started = false;

    let mut frames_measured = 0u64;
    let mut keyframes_measured = 0u64;
    let mut rtp_loss_events = 0u64;
    let mut rtp_packets_lost_total = 0u64;
    let mut rtp_ts_zero_deltas = 0u64;
    let mut rtp_ts_negative_or_wrap = 0u64;
    let mut bytes_measured = 0u64;

    let mut last_arrival: Option<Instant> = None;
    let mut last_rtp_ts: Option<i64> = None;
    let mut last_stall_t: Option<f64> = None;

    let mut arrival_deltas = Vec::<f64>::with_capacity(4096);
    let mut rtp_deltas = Vec::<f64>::with_capacity(4096);
    let mut stall_intervals = Vec::<f64>::new();
    let mut stall_events = Vec::<StallEvent>::new();
    let mut hypothesis_counts = std::collections::BTreeMap::<String, usize>::new();

    let ticks_per_ms = (clock_rate_hz.max(1) as f64) / 1000.0;

    loop {
        let now = Instant::now();
        if now >= t_end {
            break;
        }
        if !measuring && now >= t_warm {
            measuring = true;
            eprintln!("CAM5_MEASURE_START");
        }
        let item = tokio::time::timeout(Duration::from_secs(5), demuxed.next()).await;
        let Some(item_res) = (match item {
            Ok(opt) => opt,
            Err(_) => continue,
        }) else {
            break;
        };
        let Ok(retina::codec::CodecItem::VideoFrame(frame)) = item_res else {
            continue;
        };
        if !started {
            if !frame.is_random_access_point() {
                continue;
            }
            started = true;
        }

        let arrived = Instant::now();
        let rtp_ts_raw = frame.timestamp().timestamp();
        let loss = frame.loss();
        let is_kf = frame.is_random_access_point();
        let fbytes = frame.data().len();

        let arr_delta_ms = last_arrival.map(|p| arrived.duration_since(p).as_secs_f64() * 1000.0);
        let rtp_delta_ms = match last_rtp_ts {
            Some(prev) => {
                let d = rtp_ts_raw.wrapping_sub(prev);
                if d == 0 {
                    if measuring {
                        rtp_ts_zero_deltas += 1;
                    }
                    Some(0.0)
                } else if d < 0 {
                    if measuring {
                        rtp_ts_negative_or_wrap += 1;
                    }
                    None
                } else {
                    Some((d as f64) / ticks_per_ms)
                }
            }
            None => None,
        };
        last_arrival = Some(arrived);
        last_rtp_ts = Some(rtp_ts_raw);

        if !measuring {
            continue;
        }

        frames_measured += 1;
        bytes_measured += fbytes as u64;
        if is_kf {
            keyframes_measured += 1;
        }
        if loss > 0 {
            rtp_loss_events += 1;
            rtp_packets_lost_total += loss as u64;
        }

        let t_mono = (arrived.duration_since(t_start).as_secs_f64() * 1000.0).round() / 1000.0;
        let arr_high = arr_delta_ms.map(|d| d >= stall_threshold_ms).unwrap_or(false);
        let rtp_high = rtp_delta_ms.map(|d| d >= stall_threshold_ms).unwrap_or(false);

        if let Some(ad) = arr_delta_ms {
            arrival_deltas.push(ad);
        }
        if let Some(rd) = rtp_delta_ms {
            rtp_deltas.push(rd);
        }

        if arr_high || rtp_high {
            let hyp = classify_hypothesis(arr_high, rtp_delta_ms, stall_threshold_ms).to_string();
            *hypothesis_counts.entry(hyp.clone()).or_insert(0) += 1;
            if arr_high {
                if let Some(prev_s) = last_stall_t {
                    stall_intervals.push(((t_mono - prev_s) * 1000.0 * 100.0).round() / 100.0);
                }
                last_stall_t = Some(t_mono);
            }
            if stall_events.len() < MAX_STALL_EVENTS {
                stall_events.push(StallEvent {
                    t_monotonic_sec: t_mono,
                    arrival_delta_ms: (arr_delta_ms.unwrap_or(0.0) * 100.0).round() / 100.0,
                    rtp_ts_delta_ms: rtp_delta_ms.map(|d| (d * 100.0).round() / 100.0),
                    rtp_ts_raw,
                    is_keyframe: is_kf,
                    rtp_loss: loss,
                    frame_bytes: fbytes,
                    hypothesis: hyp,
                });
            }
        }
    }

    let report = PeriodicityReport {
        clock_rate_hz,
        warmup_sec,
        measure_sec,
        stall_threshold_ms,
        connect_ms,
        frames_measured,
        keyframes_measured,
        rtp_loss_events,
        rtp_packets_lost_total,
        rtp_ts_zero_deltas,
        rtp_ts_negative_or_wrap,
        bytes_measured,
        avg_fps: if measure_sec > 0.0 {
            ((frames_measured as f64 / measure_sec) * 100.0).round() / 100.0
        } else {
            0.0
        },
        arrival_delta_ms_p50: pct(&mut arrival_deltas, 50.0),
        arrival_delta_ms_p95: pct(&mut arrival_deltas, 95.0),
        arrival_delta_ms_p99: pct(&mut arrival_deltas, 99.0),
        arrival_delta_ms_max: arrival_deltas.last().map(|v| (v * 100.0).round() / 100.0),
        rtp_ts_delta_ms_p50: pct(&mut rtp_deltas, 50.0),
        rtp_ts_delta_ms_p95: pct(&mut rtp_deltas, 95.0),
        rtp_ts_delta_ms_p99: pct(&mut rtp_deltas, 99.0),
        rtp_ts_delta_ms_max: rtp_deltas.last().map(|v| (v * 100.0).round() / 100.0),
        stall_count: stall_events.len(),
        stall_intervals_ms_p50: pct(&mut stall_intervals.clone(), 50.0),
        stall_intervals_ms: stall_intervals,
        stall_events,
        hypothesis_counts,
    };
    println!("{}", serde_json::to_string(&report)?);
    Ok(())
}
