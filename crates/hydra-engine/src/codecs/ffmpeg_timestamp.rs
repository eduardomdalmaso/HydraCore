//! Bounded TimestampTracker preserving original PTS/DTS/Timebase/StreamEpoch across
//! B-frame reordering WITHOUT using PTS as a unique map key (handles duplicates and missing stamps).

use std::collections::VecDeque;
use std::time::Instant;

use crate::media::types::{CompressedPacket, Timebase};

const DEFAULT_MAX_PENDING: usize = 128;

#[derive(Debug, Clone)]
pub struct InputStamp {
    pub pts: i64,
    pub dts: i64,
    pub timebase: Timebase,
    pub timestamp_us: u64,
    pub stream_epoch: u64,
    pub sequence: u64,
    pub discontinuity: bool,
    pub enqueued_at: Instant,
}

pub struct TimestampTracker {
    max_len: usize,
    pending: VecDeque<InputStamp>,
    active_epoch: u64,
    dropped_overflow: u64,
}

impl TimestampTracker {
    pub fn new(max_len: usize) -> Self {
        Self {
            max_len: max_len.max(4),
            pending: VecDeque::with_capacity(max_len.min(DEFAULT_MAX_PENDING).max(4)),
            active_epoch: 0,
            dropped_overflow: 0,
        }
    }

    pub fn push(&mut self, pkt: &CompressedPacket) {
        if pkt.stream_epoch != self.active_epoch {
            self.clear_epoch(pkt.stream_epoch);
        }
        if self.pending.len() >= self.max_len {
            let _ = self.pending.pop_front();
            self.dropped_overflow += 1;
        }
        self.pending.push_back(InputStamp {
            pts: pkt.pts,
            dts: pkt.dts,
            timebase: pkt.timebase,
            timestamp_us: pkt.timestamp_us,
            stream_epoch: pkt.stream_epoch,
            sequence: pkt.sequence,
            discontinuity: pkt.discontinuity,
            enqueued_at: Instant::now(),
        });
    }

    /// Pops the next frame in presentation order (smallest `(pts, sequence)` within the active epoch).
    /// Handles B-frame reordering and duplicate PTS values deterministically.
    pub fn pop_next_presentation(&mut self) -> Option<InputStamp> {
        if self.pending.is_empty() {
            return None;
        }
        let mut best_idx = 0usize;
        let mut best = &self.pending[0];
        for (i, cand) in self.pending.iter().enumerate().skip(1) {
            if cand.pts < best.pts || (cand.pts == best.pts && cand.sequence < best.sequence) {
                best_idx = i;
                best = cand;
            }
        }
        self.pending.remove(best_idx)
    }

    pub fn clear_epoch(&mut self, new_epoch: u64) {
        self.pending.clear();
        self.active_epoch = new_epoch;
    }

    pub fn len(&self) -> usize {
        self.pending.len()
    }

    pub fn is_empty(&self) -> bool {
        self.pending.is_empty()
    }

    pub fn dropped_overflow(&self) -> u64 {
        self.dropped_overflow
    }
}

impl Default for TimestampTracker {
    fn default() -> Self {
        Self::new(DEFAULT_MAX_PENDING)
    }
}
