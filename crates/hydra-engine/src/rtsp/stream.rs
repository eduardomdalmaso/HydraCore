use futures_util::StreamExt;
use std::io::Write;
use std::time::{Duration, Instant};
use url::Url;

use crate::rtsp::ingest_metrics::IngestMetrics;

const STALL_THRESHOLD_MS: u64 = 500;
const READ_TIMEOUT_SECS: u64 = 5;

fn emit_metrics_stderr(metrics: &IngestMetrics) {
    if let Ok(json) = serde_json::to_string(&metrics.snapshot()) {
        let _ = writeln!(std::io::stderr(), "HYDRA_METRICS:{}", json);
    }
}

pub async fn run_stream_pipe(raw_url: &str) -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let mut url = Url::parse(raw_url)?;
    let mut creds = None;
    if !url.username().is_empty() {
        let username = super::relay_ingest::percent_decode(url.username());
        let password = super::relay_ingest::percent_decode(url.password().unwrap_or(""));
        creds = Some(retina::client::Credentials { username, password });
        let _ = url.set_username("");
        let _ = url.set_password(None);
    }

    let mut session_options = retina::client::SessionOptions::default();
    if creds.is_some() {
        session_options = session_options.creds(creds);
    }

    let mut session = retina::client::Session::describe(url, session_options).await?;
    let mut video_i = None;
    for (i, stream) in session.streams().iter().enumerate() {
        if stream.media() == "video" {
            video_i = Some(i);
            break;
        }
    }

    let video_i = video_i.ok_or("No video stream found")?;
    let setup_options = retina::client::SetupOptions::default()
        .frame_format(retina::codec::FrameFormat::SIMPLE);

    session.setup(video_i, setup_options).await?;
    let playing = session.play(retina::client::PlayOptions::default()).await?;
    let mut demuxed = playing.demuxed()?;

    let metrics_interval_ms: u64 = std::env::var("HYDRA_METRICS_INTERVAL_MS")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(0);
    let metrics = IngestMetrics::new();
    let mut last_emit = Instant::now();
    let mut last_item_at: Option<Instant> = None;

    let mut stdout = std::io::BufWriter::with_capacity(32768, std::io::stdout());
    let mut started = false;
    loop {
        let next = tokio::time::timeout(Duration::from_secs(READ_TIMEOUT_SECS), demuxed.next()).await;
        let item_opt = match next {
            Ok(opt) => opt,
            Err(_) => {
                metrics.record_read_timeout();
                if let Some(prev) = last_item_at {
                    metrics.record_upstream_gap_ms(prev.elapsed().as_millis() as u64, STALL_THRESHOLD_MS);
                }
                if metrics_interval_ms > 0 && last_emit.elapsed() >= Duration::from_millis(metrics_interval_ms) {
                    emit_metrics_stderr(&metrics);
                    last_emit = Instant::now();
                }
                continue;
            }
        };
        let Some(item_res) = item_opt else {
            break;
        };

        let now = Instant::now();
        if let Some(prev) = last_item_at {
            let gap_ms = now.duration_since(prev).as_millis() as u64;
            metrics.record_upstream_gap_ms(gap_ms, STALL_THRESHOLD_MS);
        }
        last_item_at = Some(now);

        match item_res {
            Ok(retina::codec::CodecItem::VideoFrame(frame)) => {
                let loss = frame.loss() as u64;
                if loss > 0 {
                    metrics.record_seq_gap(loss);
                }
                if !started {
                    if !frame.is_random_access_point() {
                        metrics.record_incomplete_frame_dropped();
                        continue;
                    }
                    started = true;
                }
                if let Err(e) = stdout.write_all(frame.data()) {
                    if e.kind() == std::io::ErrorKind::BrokenPipe {
                        break;
                    }
                }
                let _ = stdout.flush();
                metrics.record_frame_published(frame.data().len(), frame.is_random_access_point());
            }
            Ok(_) => {}
            Err(_) => {
                metrics.record_depacketizer_error();
            }
        }

        if metrics_interval_ms > 0 && last_emit.elapsed() >= Duration::from_millis(metrics_interval_ms) {
            emit_metrics_stderr(&metrics);
            last_emit = Instant::now();
        }
    }

    if metrics_interval_ms > 0 {
        emit_metrics_stderr(&metrics);
    }

    Ok(())
}
