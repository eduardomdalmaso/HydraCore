//! Lock-free ingest telemetry with modular RTP sequence tracking and bounded epoch history.
//! - Independent counters use AtomicU64 with Ordering::Relaxed (zero contention on hot path).
//! - RTP sequence tracking uses modular i16 deltas and resets cleanly on SSRC changes.
//! - Epoch history is strictly bounded to EPOCH_HISTORY_CAP entries (ring buffer, no unbounded map).

use std::collections::VecDeque;
use std::sync::atomic::{AtomicU64, Ordering};
use parking_lot::Mutex;
use serde::Serialize;

pub const EPOCH_HISTORY_CAP: usize = 16;

#[derive(Debug, Default)]
pub struct RtpSeqTracker {
    initialized: bool,
    last_ssrc: u32,
    last_seq: u16,
}

#[derive(Debug, Default, PartialEq, Eq)]
pub enum RtpSeqOutcome {
    #[default]
    InOrder,
    FirstPacket,
    SsrcChanged,
    Duplicate,
    Reordered,
    Gap { missing: u64 },
}

impl RtpSeqTracker {
    pub fn new() -> Self {
        Self::default()
    }

    /// Evaluates a packet's (ssrc, seq) using modular i16 arithmetic to handle u16 wraparound.
    pub fn observe(&mut self, ssrc: u32, seq: u16) -> RtpSeqOutcome {
        if !self.initialized {
            self.initialized = true;
            self.last_ssrc = ssrc;
            self.last_seq = seq;
            return RtpSeqOutcome::FirstPacket;
        }
        if ssrc != self.last_ssrc {
            self.last_ssrc = ssrc;
            self.last_seq = seq;
            return RtpSeqOutcome::SsrcChanged;
        }
        let delta = seq.wrapping_sub(self.last_seq) as i16;
        if delta == 0 {
            return RtpSeqOutcome::Duplicate;
        }
        if delta < 0 {
            return RtpSeqOutcome::Reordered;
        }
        self.last_seq = seq;
        if delta > 1 {
            RtpSeqOutcome::Gap {
                missing: (delta - 1) as u64,
            }
        } else {
            RtpSeqOutcome::InOrder
        }
    }
}

#[derive(Debug, Clone, Serialize, PartialEq, Eq)]
pub struct EpochSummary {
    pub epoch: u64,
    pub rtp_seq_gaps: u64,
    pub rtp_packets_missing_estimate: u64,
    pub frames_published: u64,
    pub incomplete_frames_dropped: u64,
    pub depacketizer_errors: u64,
    pub upstream_stalls: u64,
    pub max_upstream_gap_ms: u64,
}

#[derive(Debug, Clone, Serialize)]
pub struct IngestMetricsSnapshot {
    pub stream_epoch: u64,
    pub rtp_packets_received: u64,
    pub rtp_packets_duplicate: u64,
    pub rtp_packets_reordered: u64,
    pub ssrc_changes: u64,
    pub rtp_seq_gaps: u64,
    pub rtp_packets_missing_estimate: u64,
    pub frames_received: u64,
    pub frames_published: u64,
    pub keyframes_published: u64,
    pub incomplete_frames_dropped: u64,
    pub depacketizer_errors: u64,
    pub tcp_bytes_received: u64,
    pub upstream_stalls: u64,
    pub max_upstream_gap_ms: u64,
    pub rtsp_read_timeouts: u64,
    pub epoch_history_cap: usize,
    pub epoch_history: Vec<EpochSummary>,
}

/// Thread-safe, zero-contention telemetry counters for an RTSP ingest session.
pub struct IngestMetrics {
    stream_epoch: AtomicU64,
    rtp_packets_received: AtomicU64,
    rtp_packets_duplicate: AtomicU64,
    rtp_packets_reordered: AtomicU64,
    ssrc_changes: AtomicU64,
    rtp_seq_gaps: AtomicU64,
    rtp_packets_missing_estimate: AtomicU64,
    frames_received: AtomicU64,
    frames_published: AtomicU64,
    keyframes_published: AtomicU64,
    incomplete_frames_dropped: AtomicU64,
    depacketizer_errors: AtomicU64,
    tcp_bytes_received: AtomicU64,
    upstream_stalls: AtomicU64,
    max_upstream_gap_ms: AtomicU64,
    rtsp_read_timeouts: AtomicU64,
    // Per-epoch accumulators reset only on rotate_epoch (cold path).
    ep_gaps: AtomicU64,
    ep_missing: AtomicU64,
    ep_published: AtomicU64,
    ep_incomplete: AtomicU64,
    ep_depkt_err: AtomicU64,
    ep_stalls: AtomicU64,
    ep_max_gap_ms: AtomicU64,
    epoch_history: Mutex<VecDeque<EpochSummary>>,
}

impl Default for IngestMetrics {
    fn default() -> Self {
        Self::new()
    }
}

impl IngestMetrics {
    pub fn new() -> Self {
        Self {
            stream_epoch: AtomicU64::new(1),
            rtp_packets_received: AtomicU64::new(0),
            rtp_packets_duplicate: AtomicU64::new(0),
            rtp_packets_reordered: AtomicU64::new(0),
            ssrc_changes: AtomicU64::new(0),
            rtp_seq_gaps: AtomicU64::new(0),
            rtp_packets_missing_estimate: AtomicU64::new(0),
            frames_received: AtomicU64::new(0),
            frames_published: AtomicU64::new(0),
            keyframes_published: AtomicU64::new(0),
            incomplete_frames_dropped: AtomicU64::new(0),
            depacketizer_errors: AtomicU64::new(0),
            tcp_bytes_received: AtomicU64::new(0),
            upstream_stalls: AtomicU64::new(0),
            max_upstream_gap_ms: AtomicU64::new(0),
            rtsp_read_timeouts: AtomicU64::new(0),
            ep_gaps: AtomicU64::new(0),
            ep_missing: AtomicU64::new(0),
            ep_published: AtomicU64::new(0),
            ep_incomplete: AtomicU64::new(0),
            ep_depkt_err: AtomicU64::new(0),
            ep_stalls: AtomicU64::new(0),
            ep_max_gap_ms: AtomicU64::new(0),
            epoch_history: Mutex::new(VecDeque::with_capacity(EPOCH_HISTORY_CAP)),
        }
    }

    pub fn record_rtp_outcome(&self, outcome: RtpSeqOutcome, raw_bytes: usize) {
        self.rtp_packets_received.fetch_add(1, Ordering::Relaxed);
        self.tcp_bytes_received.fetch_add(raw_bytes as u64, Ordering::Relaxed);
        match outcome {
            RtpSeqOutcome::Duplicate => {
                self.rtp_packets_duplicate.fetch_add(1, Ordering::Relaxed);
            }
            RtpSeqOutcome::Reordered => {
                self.rtp_packets_reordered.fetch_add(1, Ordering::Relaxed);
            }
            RtpSeqOutcome::SsrcChanged => {
                self.ssrc_changes.fetch_add(1, Ordering::Relaxed);
            }
            RtpSeqOutcome::Gap { missing } => {
                self.record_seq_gap(missing);
            }
            RtpSeqOutcome::FirstPacket | RtpSeqOutcome::InOrder => {}
        }
    }

    /// Records a detected RTP gap (1 event, `missing` estimated packets lost).
    pub fn record_seq_gap(&self, missing: u64) {
        self.rtp_seq_gaps.fetch_add(1, Ordering::Relaxed);
        self.rtp_packets_missing_estimate.fetch_add(missing, Ordering::Relaxed);
        self.ep_gaps.fetch_add(1, Ordering::Relaxed);
        self.ep_missing.fetch_add(missing, Ordering::Relaxed);
    }

    pub fn record_frame_published(&self, payload_bytes: usize, is_keyframe: bool) {
        self.frames_received.fetch_add(1, Ordering::Relaxed);
        self.frames_published.fetch_add(1, Ordering::Relaxed);
        self.ep_published.fetch_add(1, Ordering::Relaxed);
        self.tcp_bytes_received.fetch_add(payload_bytes as u64, Ordering::Relaxed);
        if is_keyframe {
            self.keyframes_published.fetch_add(1, Ordering::Relaxed);
        }
    }

    pub fn record_incomplete_frame_dropped(&self) {
        self.frames_received.fetch_add(1, Ordering::Relaxed);
        self.incomplete_frames_dropped.fetch_add(1, Ordering::Relaxed);
        self.ep_incomplete.fetch_add(1, Ordering::Relaxed);
    }

    pub fn record_depacketizer_error(&self) {
        self.depacketizer_errors.fetch_add(1, Ordering::Relaxed);
        self.ep_depkt_err.fetch_add(1, Ordering::Relaxed);
    }

    pub fn record_upstream_gap_ms(&self, gap_ms: u64, stall_threshold_ms: u64) {
        self.max_upstream_gap_ms.fetch_max(gap_ms, Ordering::Relaxed);
        self.ep_max_gap_ms.fetch_max(gap_ms, Ordering::Relaxed);
        if gap_ms >= stall_threshold_ms {
            self.upstream_stalls.fetch_add(1, Ordering::Relaxed);
            self.ep_stalls.fetch_add(1, Ordering::Relaxed);
        }
    }

    pub fn record_read_timeout(&self) {
        self.rtsp_read_timeouts.fetch_add(1, Ordering::Relaxed);
    }

    /// Saves current epoch summary into bounded ring buffer and advances StreamEpoch.
    pub fn rotate_epoch(&self) -> u64 {
        let prev = self.stream_epoch.fetch_add(1, Ordering::Relaxed);
        let summary = EpochSummary {
            epoch: prev,
            rtp_seq_gaps: self.ep_gaps.swap(0, Ordering::Relaxed),
            rtp_packets_missing_estimate: self.ep_missing.swap(0, Ordering::Relaxed),
            frames_published: self.ep_published.swap(0, Ordering::Relaxed),
            incomplete_frames_dropped: self.ep_incomplete.swap(0, Ordering::Relaxed),
            depacketizer_errors: self.ep_depkt_err.swap(0, Ordering::Relaxed),
            upstream_stalls: self.ep_stalls.swap(0, Ordering::Relaxed),
            max_upstream_gap_ms: self.ep_max_gap_ms.swap(0, Ordering::Relaxed),
        };
        let mut hist = self.epoch_history.lock();
        if hist.len() >= EPOCH_HISTORY_CAP {
            hist.pop_front();
        }
        hist.push_back(summary);
        prev + 1
    }

    pub fn snapshot(&self) -> IngestMetricsSnapshot {
        let hist = self.epoch_history.lock().iter().cloned().collect();
        IngestMetricsSnapshot {
            stream_epoch: self.stream_epoch.load(Ordering::Relaxed),
            rtp_packets_received: self.rtp_packets_received.load(Ordering::Relaxed),
            rtp_packets_duplicate: self.rtp_packets_duplicate.load(Ordering::Relaxed),
            rtp_packets_reordered: self.rtp_packets_reordered.load(Ordering::Relaxed),
            ssrc_changes: self.ssrc_changes.load(Ordering::Relaxed),
            rtp_seq_gaps: self.rtp_seq_gaps.load(Ordering::Relaxed),
            rtp_packets_missing_estimate: self.rtp_packets_missing_estimate.load(Ordering::Relaxed),
            frames_received: self.frames_received.load(Ordering::Relaxed),
            frames_published: self.frames_published.load(Ordering::Relaxed),
            keyframes_published: self.keyframes_published.load(Ordering::Relaxed),
            incomplete_frames_dropped: self.incomplete_frames_dropped.load(Ordering::Relaxed),
            depacketizer_errors: self.depacketizer_errors.load(Ordering::Relaxed),
            tcp_bytes_received: self.tcp_bytes_received.load(Ordering::Relaxed),
            upstream_stalls: self.upstream_stalls.load(Ordering::Relaxed),
            max_upstream_gap_ms: self.max_upstream_gap_ms.load(Ordering::Relaxed),
            rtsp_read_timeouts: self.rtsp_read_timeouts.load(Ordering::Relaxed),
            epoch_history_cap: EPOCH_HISTORY_CAP,
            epoch_history: hist,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rtp_seq_wraparound_and_gap_estimate() {
        let mut t = RtpSeqTracker::new();
        assert_eq!(t.observe(0x1234, 65534), RtpSeqOutcome::FirstPacket);
        assert_eq!(t.observe(0x1234, 65535), RtpSeqOutcome::InOrder);
        assert_eq!(t.observe(0x1234, 0), RtpSeqOutcome::InOrder);
        assert_eq!(t.observe(0x1234, 0), RtpSeqOutcome::Duplicate);
        assert_eq!(t.observe(0x1234, 65535), RtpSeqOutcome::Reordered);
        assert_eq!(t.observe(0x1234, 2), RtpSeqOutcome::Gap { missing: 1 });
        assert_eq!(t.observe(0x1234, 53), RtpSeqOutcome::Gap { missing: 50 });
        // SSRC change resets cleanly without false gap.
        assert_eq!(t.observe(0x9999, 10), RtpSeqOutcome::SsrcChanged);
        assert_eq!(t.observe(0x9999, 11), RtpSeqOutcome::InOrder);
    }

    #[test]
    fn metrics_bounded_epoch_ring_and_totals() {
        let m = IngestMetrics::new();
        m.record_seq_gap(1);
        m.record_seq_gap(50);
        m.record_incomplete_frame_dropped();
        m.record_depacketizer_error();
        m.record_upstream_gap_ms(8671, 500);
        m.record_read_timeout();

        for _ in 0..25 {
            m.rotate_epoch();
        }
        let s = m.snapshot();
        assert_eq!(s.rtp_seq_gaps, 2);
        assert_eq!(s.rtp_packets_missing_estimate, 51);
        assert_eq!(s.incomplete_frames_dropped, 1);
        assert_eq!(s.depacketizer_errors, 1);
        assert_eq!(s.upstream_stalls, 1);
        assert_eq!(s.max_upstream_gap_ms, 8671);
        assert_eq!(s.rtsp_read_timeouts, 1);
        assert_eq!(s.epoch_history.len(), EPOCH_HISTORY_CAP);
        assert_eq!(s.epoch_history.last().unwrap().epoch, 25);
    }
}
