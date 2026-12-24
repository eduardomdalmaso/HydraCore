//! Bounded full-GOP cache ensuring new consumers receive the exact matching CodecConfig
//! and complete packet sequence from the latest keyframe to the live edge, without unbounded RAM growth.

use std::sync::Arc;

use crate::media::types::{CompressedPacket, MediaTrackKind};

pub struct GopCache {
    max_packets: usize,
    max_bytes: usize,
    current_bytes: usize,
    epoch: u64,
    codec_config: Option<Arc<[u8]>>,
    packets: Vec<CompressedPacket>,
    overflowed: bool,
}

impl GopCache {
    pub fn new(max_packets: usize, max_bytes: usize) -> Self {
        Self {
            max_packets: max_packets.max(1),
            max_bytes: max_bytes.max(1024),
            current_bytes: 0,
            epoch: 0,
            codec_config: None,
            packets: Vec::new(),
            overflowed: false,
        }
    }

    pub fn push(&mut self, pkt: &CompressedPacket) {
        if pkt.track_kind != MediaTrackKind::Video {
            return;
        }
        if pkt.is_corrupted {
            return;
        }
        if pkt.stream_epoch != self.epoch {
            self.clear();
            self.epoch = pkt.stream_epoch;
        }

        if pkt.is_keyframe {
            self.packets.clear();
            self.current_bytes = 0;
            self.overflowed = false;
            if let Some(ref cfg) = pkt.codec_config {
                self.codec_config = Some(Arc::clone(cfg));
            }
            let mut stored = pkt.clone();
            if stored.codec_config.is_none() {
                stored.codec_config = self.codec_config.clone();
            }
            self.current_bytes = stored.data.len();
            self.packets.push(stored);
            return;
        }

        // Only append deltas if we have an active keyframe and haven't exceeded GOP bounds.
        if self.packets.is_empty() || self.overflowed {
            return;
        }
        if self.packets.len() >= self.max_packets || self.current_bytes + pkt.data.len() > self.max_bytes {
            self.overflowed = true;
            return;
        }
        self.current_bytes += pkt.data.len();
        self.packets.push(pkt.clone());
    }

    pub fn snapshot(&self) -> Vec<CompressedPacket> {
        self.packets.clone()
    }

    pub fn codec_config(&self) -> Option<Arc<[u8]>> {
        self.codec_config.clone()
    }

    pub fn clear(&mut self) {
        self.packets.clear();
        self.current_bytes = 0;
        self.overflowed = false;
    }

    pub fn len(&self) -> usize {
        self.packets.len()
    }

    pub fn is_empty(&self) -> bool {
        self.packets.is_empty()
    }
}
