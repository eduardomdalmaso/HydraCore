//! Phase 2 real-decoder benchmark example:
//! Live RTSP/TCP camera -> HydraFrameManager + real FfmpegDecoder (Software | Cuvid) -> SHM v2.
//! Strictly refuses silent fallback when --backend cuvid is requested.
//! URL is read strictly from env var HYDRA_DECODE_URL (never argv / never logged).

use std::env;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use futures_util::StreamExt;
use hydra_engine::codecs::ffmpeg_decoder::FfmpegDecoder;
use hydra_engine::codecs::ffmpeg_policy::DecoderBackendPolicy;
use hydra_engine::codecs::{
    CodecAdapter, CodecError, DecoderBackendKind, DecoderCapabilities, DecoderConfig, RawDecodedFrame,
};
use hydra_engine::frame::HydraFrameManager;
use hydra_engine::media::types::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, PixelFormat, Timebase};
use parking_lot::Mutex;
use serde::Serialize;
use url::Url;

#[derive(Debug, Default, Clone)]
struct DecoderMeta {
    active_backend: Option<String>,
    fallback_reason: Option<String>,
    crash_recoveries: u64,
    ffmpeg_child_pid: Option<u32>,
    decode_e2e_us: Vec<u64>,
    record_e2e: bool,
}

struct TrackedFfmpegDecoder {
    inner: FfmpegDecoder,
    meta: Arc<Mutex<DecoderMeta>>,
}

impl TrackedFfmpegDecoder {
    fn sync_meta(&mut self) {
        let e2e = self.inner.take_decode_e2e_samples_us();
        let mut m = self.meta.lock();
        m.active_backend = self.inner.active_backend().map(|b| format!("{:?}", b));
        m.fallback_reason = self.inner.fallback_reason().map(|s| s.to_string());
        m.crash_recoveries = self.inner.crash_recoveries();
        m.ffmpeg_child_pid = self.inner.child_pid();
        if m.record_e2e && !e2e.is_empty() {
            m.decode_e2e_us.extend(e2e);
        }
    }
}

impl CodecAdapter for TrackedFfmpegDecoder {
    fn backend_kind(&self) -> DecoderBackendKind {
        self.inner.backend_kind()
    }
    fn capabilities(&self) -> DecoderCapabilities {
        self.inner.capabilities()
    }
    fn configure(&mut self, cfg: &DecoderConfig) -> Result<(), CodecError> {
        let r = self.inner.configure(cfg);
        self.sync_meta();
        r
    }
    fn push_packet(&mut self, pkt: &CompressedPacket) -> Result<Vec<RawDecodedFrame>, CodecError> {
        let r = self.inner.push_packet(pkt);
        self.sync_meta();
        r
    }
    fn flush(&mut self) -> Result<Vec<RawDecodedFrame>, CodecError> {
        let r = self.inner.flush();
        self.sync_meta();
        r
    }
    fn reset(&mut self) -> Result<(), CodecError> {
        let r = self.inner.reset();
        self.sync_meta();
        r
    }
}

#[derive(Debug, Serialize)]
struct RealDecodeReport {
    codec: String,
    requested_backend: String,
    active_backend: Option<String>,
    fallback_reason: Option<String>,
    ffmpeg_child_pid: Option<u32>,
    crash_recoveries: u64,
    shm_key: String,
    width: u32,
    height: u32,
    consumers: usize,
    decoder_instances: u64,
    warmup_sec: f64,
    measure_sec: f64,
    frames_ingested: u64,
    decoded_frames: u64,
    published_frames: u64,
    writer_dropped_frames: u64,
    decode_fps: f64,
    push_packet_us_p50: Option<u64>,
    push_packet_us_p95: Option<u64>,
    push_packet_us_p99: Option<u64>,
    decode_e2e_us_p50: Option<u64>,
    decode_e2e_us_p95: Option<u64>,
    decode_e2e_us_p99: Option<u64>,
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

#[tokio::main(flavor = "current_thread")]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let args: Vec<String> = env::args().collect();
    let raw_url = env::var("HYDRA_DECODE_URL").map_err(|_| "HYDRA_DECODE_URL not set")?;
    let codec_str = parse_arg(&args, "--codec", "h264".to_string());
    let backend_str = parse_arg(&args, "--backend", "software".to_string());
    let consumers: usize = parse_arg(&args, "--consumers", 1).max(1);
    let width: u32 = parse_arg(&args, "--width", 1280);
    let height: u32 = parse_arg(&args, "--height", 720);
    let warmup_sec: f64 = parse_arg(&args, "--warmup-sec", 5.0);
    let measure_sec: f64 = parse_arg(&args, "--measure-sec", 20.0);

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

    let dec_instances = Arc::new(AtomicU64::new(0));
    let dec_counter = Arc::clone(&dec_instances);
    let shared_meta = Arc::new(Mutex::new(DecoderMeta::default()));
    let meta_factory = Arc::clone(&shared_meta);

    let mgr = HydraFrameManager::new(
        Duration::from_secs(2),
        Arc::new(move || {
            dec_counter.fetch_add(1, Ordering::Relaxed);
            Box::new(TrackedFfmpegDecoder {
                inner: FfmpegDecoder::new(policy),
                meta: Arc::clone(&meta_factory),
            })
        }),
    );

    let src_id = format!("realdec_{}_{}", codec_str, backend_str);
    let mut handles = Vec::with_capacity(consumers);
    for i in 0..consumers {
        handles.push(mgr.register_consumer(
            &src_id,
            codec,
            PixelFormat::Nv12,
            width,
            height,
            vec![],
            &format!("c_{}", i),
        )?);
    }
    let key = handles[0].key.clone();
    let shm_key = handles[0].shm_key.clone();
    let gen = handles[0].generation;
    eprintln!("REAL_DECODE_READY:{}", shm_key);

    let t_start = Instant::now();
    let t_warm = t_start + Duration::from_secs_f64(warmup_sec);
    let t_end = t_warm + Duration::from_secs_f64(measure_sec);
    let mut measuring = false;
    let mut started = false;
    let mut seq = 0u64;
    let mut frames_ingested = 0u64;
    let mut base_decoded = 0u64;
    let mut base_dropped = 0u64;
    let mut lats = Vec::<u64>::with_capacity(2048);

    loop {
        let now = Instant::now();
        if now >= t_end {
            break;
        }
        if !measuring && now >= t_warm {
            measuring = true;
            let snap = mgr.metrics(&key);
            base_decoded = snap.as_ref().map(|s| s.decoded_frames).unwrap_or(0);
            base_dropped = snap.as_ref().map(|s| s.writer_dropped_frames).unwrap_or(0);
            let mut m = shared_meta.lock();
            m.record_e2e = true;
            m.decode_e2e_us.clear();
            eprintln!("REAL_DECODE_MEASURE_START:pid={}", m.ffmpeg_child_pid.unwrap_or(0));
        }

        let item = tokio::time::timeout(Duration::from_secs(3), demuxed.next()).await;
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

        seq += 1;
        let ts = frame.timestamp().timestamp();
        let pkt = CompressedPacket {
            source_id: Arc::from(src_id.as_str()),
            track_kind: MediaTrackKind::Video,
            codec,
            payload_format: PayloadFormat::AnnexB,
            codec_config: None,
            pts: ts,
            dts: ts,
            duration: 3_000,
            timebase: Timebase::RTP_90KHZ,
            timestamp_us: t_start.elapsed().as_micros() as u64,
            is_keyframe: frame.is_random_access_point(),
            is_corrupted: false,
            sequence: seq,
            stream_epoch: 1,
            discontinuity: false,
            data: Arc::from(frame.data()),
        };

        let t0 = Instant::now();
        if let Err(e) = mgr.push_packet(&key, gen, &pkt) {
            eprintln!("REAL_DECODE_PUSH_ERR:{}", e);
        }
        if measuring {
            frames_ingested += 1;
            lats.push(t0.elapsed().as_micros() as u64);
        }
    }
    eprintln!("REAL_DECODE_LOOP_DONE:ingested={}", frames_ingested);

    let snap = mgr.metrics(&key);
    let total_dec = snap.as_ref().map(|s| s.decoded_frames).unwrap_or(0);
    let total_drop = snap.as_ref().map(|s| s.writer_dropped_frames).unwrap_or(0);
    let decoded = total_dec.saturating_sub(base_decoded);
    let dropped = total_drop.saturating_sub(base_dropped);
    let mut m = shared_meta.lock().clone();
    let report = RealDecodeReport {
        codec: codec_str,
        requested_backend: backend_str,
        active_backend: m.active_backend,
        fallback_reason: m.fallback_reason,
        ffmpeg_child_pid: m.ffmpeg_child_pid,
        crash_recoveries: m.crash_recoveries,
        shm_key,
        width,
        height,
        consumers,
        decoder_instances: dec_instances.load(Ordering::Relaxed),
        warmup_sec,
        measure_sec,
        frames_ingested,
        decoded_frames: decoded,
        published_frames: decoded.saturating_sub(dropped),
        writer_dropped_frames: dropped,
        decode_fps: if measure_sec > 0.0 {
            ((decoded as f64 / measure_sec) * 100.0).round() / 100.0
        } else {
            0.0
        },
        push_packet_us_p50: pct(&mut lats, 50.0),
        push_packet_us_p95: pct(&mut lats, 95.0),
        push_packet_us_p99: pct(&mut lats, 99.0),
        decode_e2e_us_p50: pct(&mut m.decode_e2e_us, 50.0),
        decode_e2e_us_p95: pct(&mut m.decode_e2e_us, 95.0),
        decode_e2e_us_p99: pct(&mut m.decode_e2e_us, 99.0),
    };
    println!("{}", serde_json::to_string(&report)?);
    Ok(())
}
