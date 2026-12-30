//! Managed background RTSP relay ingest runner for Control API sessions.

use std::sync::Arc;

use bytes::Bytes;
use tokio::sync::{broadcast, oneshot};
use tokio::task::JoinHandle;

use super::StartSessionRequest;
use crate::media::MediaSession;
use crate::rtsp::ingest_metrics::{IngestMetrics, RtpSeqOutcome, RtpSeqTracker};
use crate::rtsp::relay_ingest::run_relay_ingest;

struct AbortOnDrop(JoinHandle<()>);

impl Drop for AbortOnDrop {
    fn drop(&mut self) {
        self.0.abort();
    }
}

fn percent_encode_userinfo(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for b in raw.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'.' | b'_' | b'~' => {
                out.push(b as char);
            }
            _ => {
                use std::fmt::Write;
                let _ = write!(&mut out, "%{:02X}", b);
            }
        }
    }
    out
}

/// Builds an ephemeral RTSP URL purely in memory (never logged or persisted).
/// Returns None for synthetic/test sessions without host_ip or non-RTSP kinds.
pub(super) fn build_rtsp_url(req: &StartSessionRequest) -> Option<String> {
    let host = req.host_ip.trim();
    if host.is_empty() {
        return None;
    }
    let kind = req.kind.trim().to_ascii_lowercase();
    if !kind.is_empty() && kind != "rtsp" && kind != "rtsps" {
        return None;
    }
    let scheme = if kind == "rtsps" { "rtsps" } else { "rtsp" };
    let port = if req.port > 0 { req.port } else { 554 };
    let path = if req.path.trim().is_empty() {
        "/".to_string()
    } else if req.path.starts_with('/') {
        req.path.clone()
    } else {
        format!("/{}", req.path)
    };
    let host_fmt = if host.contains(':') && !host.starts_with('[') {
        format!("[{}]", host)
    } else {
        host.to_string()
    };
    if req.username.is_empty() {
        Some(format!("{}://{}:{}{}", scheme, host_fmt, port, path))
    } else {
        let user = percent_encode_userinfo(&req.username);
        let pass = percent_encode_userinfo(&req.secret);
        Some(format!("{}://{}:{}@{}:{}{}", scheme, user, pass, host_fmt, port, path))
    }
}

/// Spawns RTSP ingest and live telemetry accounting for a Control API session.
/// Aborting the returned JoinHandle cleanly aborts both the ingest and bridge tasks.
pub(super) fn spawn_session_ingest(
    raw_url: String,
    media: Arc<MediaSession>,
    metrics: Arc<IngestMetrics>,
) -> JoinHandle<()> {
    let (tx, mut rx) = broadcast::channel::<Bytes>(512);
    let (sdp_tx, _sdp_rx) = oneshot::channel::<String>();

    tokio::spawn(async move {
        let _relay_guard = AbortOnDrop(tokio::spawn(async move {
            let _ = run_relay_ingest(raw_url, tx, sdp_tx).await;
        }));

        let mut seq_tracker = RtpSeqTracker::new();
        let mut frame_buf: Vec<u8> = Vec::with_capacity(4096);
        loop {
            match rx.recv().await {
                Ok(chunk) => {
                    let len = chunk.len();
                    media.record_transport_activity(len as u64);
                    frame_buf.extend_from_slice(&chunk);
                    let mut parsed_any = false;
                    while frame_buf.len() >= 4 {
                        if frame_buf[0] != b'$' {
                            frame_buf.clear();
                            break;
                        }
                        let payload_len = u16::from_be_bytes([frame_buf[2], frame_buf[3]]) as usize;
                        let total_len = 4 + payload_len;
                        if frame_buf.len() < total_len {
                            break;
                        }
                        parsed_any = true;
                        if payload_len >= 12 {
                            let seq = u16::from_be_bytes([frame_buf[6], frame_buf[7]]);
                            let ssrc = u32::from_be_bytes([
                                frame_buf[12],
                                frame_buf[13],
                                frame_buf[14],
                                frame_buf[15],
                            ]);
                            let outcome = seq_tracker.observe(ssrc, seq);
                            metrics.record_rtp_outcome(outcome, total_len);
                        } else {
                            metrics.record_rtp_outcome(RtpSeqOutcome::InOrder, total_len);
                        }
                        frame_buf.drain(..total_len);
                    }
                    if !parsed_any && frame_buf.is_empty() {
                        metrics.record_rtp_outcome(RtpSeqOutcome::InOrder, len);
                    }
                }
                Err(broadcast::error::RecvError::Lagged(skipped)) => {
                    metrics.record_seq_gap(skipped);
                }
                Err(broadcast::error::RecvError::Closed) => break,
            }
        }
    })
}
