//! HydraMedia CompressedMediaHub: 1->N zero-copy fan-out with per-consumer bounded queues,
//! track-aware drop policies (Video: GOP-aware to next keyframe; Audio/Data: DropOldest),
//! full GOP replay on subscribe, and clean StreamEpoch reconnects.

use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Instant;

use parking_lot::Mutex;
use tokio::sync::Notify;

use crate::media::gop_cache::GopCache;
use crate::media::types::{CompressedPacket, DropPolicy, MediaTrackKind};

const DEFAULT_GOP_MAX_PACKETS: usize = 150;
const DEFAULT_GOP_MAX_BYTES: usize = 8 * 1024 * 1024;

struct ConsumerQueue {
    capacity: usize,
    queue: VecDeque<CompressedPacket>,
    awaiting_video_keyframe: bool,
    pending_discontinuity: bool,
    dropped_packets: u64,
    notify: Arc<Notify>,
}

impl ConsumerQueue {
    fn new(capacity: usize) -> Self {
        Self {
            capacity: capacity.max(2),
            queue: VecDeque::with_capacity(capacity.max(2)),
            awaiting_video_keyframe: false,
            pending_discontinuity: false,
            dropped_packets: 0,
            notify: Arc::new(Notify::new()),
        }
    }

    fn enqueue(&mut self, pkt: &CompressedPacket, fallback_config: &Option<Arc<[u8]>>) -> usize {
        let policy = pkt.track_kind.default_drop_policy();

        match policy {
            DropPolicy::GopAwareToKeyframe => {
                if self.awaiting_video_keyframe {
                    if !pkt.is_keyframe || pkt.is_corrupted {
                        self.dropped_packets += 1;
                        return 0;
                    }
                    self.awaiting_video_keyframe = false;
                    self.pending_discontinuity = true;
                }

                if self.queue.len() >= self.capacity {
                    if pkt.is_keyframe && !pkt.is_corrupted {
                        // Evict stale queued video packets to make room for the fresh keyframe.
                        let evicted = self.queue.len() as u64;
                        self.queue.clear();
                        self.dropped_packets += evicted;
                        self.pending_discontinuity = true;
                    } else {
                        self.dropped_packets += 1;
                        self.awaiting_video_keyframe = true;
                        return 0;
                    }
                }

                let mut out = pkt.clone();
                if self.pending_discontinuity {
                    out.discontinuity = true;
                    if out.is_keyframe && out.codec_config.is_none() {
                        out.codec_config = fallback_config.clone();
                    }
                    self.pending_discontinuity = false;
                }
                let bytes = out.data.len();
                self.queue.push_back(out);
                self.notify.notify_one();
                bytes
            }
            DropPolicy::DropOldest => {
                if self.queue.len() >= self.capacity {
                    let _ = self.queue.pop_front();
                    self.dropped_packets += 1;
                    self.pending_discontinuity = true;
                }
                let mut out = pkt.clone();
                if self.pending_discontinuity {
                    out.discontinuity = true;
                    self.pending_discontinuity = false;
                }
                let bytes = out.data.len();
                self.queue.push_back(out);
                self.notify.notify_one();
                bytes
            }
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HubMetrics {
    pub source_id: String,
    pub stream_epoch: u64,
    pub reconnect_count: u64,
    pub published_packets: u64,
    pub rx_bytes_total: u64,
    pub tx_bytes_total: u64,
    pub last_packet_age_ms: Option<u64>,
    pub consumer_count: usize,
    pub total_dropped_packets: u64,
    pub gop_cached_packets: usize,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ConsumerStats {
    pub consumer_id: String,
    pub queued_packets: usize,
    pub dropped_packets: u64,
    pub awaiting_keyframe: bool,
}

pub struct CompressedMediaHub {
    source_id: Arc<str>,
    inner: Mutex<HubInner>,
    published_packets: AtomicU64,
    rx_bytes_total: AtomicU64,
    tx_bytes_total: AtomicU64,
    started_at: Instant,
    last_packet_ms_plus1: AtomicU64,
}

struct HubInner {
    stream_epoch: u64,
    reconnect_count: u64,
    mark_next_discontinuity: bool,
    gop_cache: GopCache,
    consumers: HashMap<String, Arc<Mutex<ConsumerQueue>>>,
}

pub struct CompressedSubscriber {
    pub consumer_id: String,
    hub: Arc<CompressedMediaHub>,
    queue: Arc<Mutex<ConsumerQueue>>,
    notify: Arc<Notify>,
}

impl CompressedSubscriber {
    pub fn try_recv(&self) -> Option<CompressedPacket> {
        self.queue.lock().queue.pop_front()
    }

    pub async fn recv(&self) -> CompressedPacket {
        loop {
            if let Some(pkt) = self.try_recv() {
                return pkt;
            }
            self.notify.notified().await;
        }
    }

    pub fn stats(&self) -> ConsumerStats {
        let q = self.queue.lock();
        ConsumerStats {
            consumer_id: self.consumer_id.clone(),
            queued_packets: q.queue.len(),
            dropped_packets: q.dropped_packets,
            awaiting_keyframe: q.awaiting_video_keyframe,
        }
    }
}

impl Drop for CompressedSubscriber {
    fn drop(&mut self) {
        self.hub.unsubscribe(&self.consumer_id);
    }
}

impl CompressedMediaHub {
    pub fn new(source_id: impl Into<Arc<str>>) -> Arc<Self> {
        Arc::new(Self {
            source_id: source_id.into(),
            inner: Mutex::new(HubInner {
                stream_epoch: 1,
                reconnect_count: 0,
                mark_next_discontinuity: false,
                gop_cache: GopCache::new(DEFAULT_GOP_MAX_PACKETS, DEFAULT_GOP_MAX_BYTES),
                consumers: HashMap::new(),
            }),
            published_packets: AtomicU64::new(0),
            rx_bytes_total: AtomicU64::new(0),
            tx_bytes_total: AtomicU64::new(0),
            started_at: Instant::now(),
            last_packet_ms_plus1: AtomicU64::new(0),
        })
    }

    pub fn source_id(&self) -> &Arc<str> {
        &self.source_id
    }

    pub fn current_epoch(&self) -> u64 {
        self.inner.lock().stream_epoch
    }

    /// Signals an upstream camera reconnect: increments StreamEpoch, clears stale GOP cache,
    /// and marks the next keyframe with discontinuity=true without disconnecting consumers.
    pub fn begin_new_epoch(&self) -> u64 {
        let mut inner = self.inner.lock();
        inner.stream_epoch += 1;
        inner.reconnect_count += 1;
        inner.mark_next_discontinuity = true;
        inner.gop_cache.clear();
        for q_arc in inner.consumers.values() {
            let mut q = q_arc.lock();
            q.awaiting_video_keyframe = true;
            q.pending_discontinuity = true;
        }
        inner.stream_epoch
    }

    /// Registers a consumer with its own bounded queue and replays the full cached GOP if available.
    pub fn subscribe(self: &Arc<Self>, consumer_id: impl Into<String>, queue_capacity: usize) -> CompressedSubscriber {
        let cid = consumer_id.into();
        let queue = Arc::new(Mutex::new(ConsumerQueue::new(queue_capacity)));
        let notify = Arc::clone(&queue.lock().notify);

        {
            let mut inner = self.inner.lock();
            let replay = inner.gop_cache.snapshot();
            let cfg = inner.gop_cache.codec_config();
            if !replay.is_empty() {
                let mut q = queue.lock();
                for pkt in &replay {
                    q.enqueue(pkt, &cfg);
                }
            }
            inner.consumers.insert(cid.clone(), Arc::clone(&queue));
        }

        CompressedSubscriber {
            consumer_id: cid,
            hub: Arc::clone(self),
            queue,
            notify,
        }
    }

    pub fn unsubscribe(&self, consumer_id: &str) {
        self.inner.lock().consumers.remove(consumer_id);
    }

    /// Publishes a CompressedPacket non-blockingly to every registered consumer.
    /// Slow consumers never block ingestion or healthy consumers.
    pub fn publish(&self, mut pkt: CompressedPacket) {
        let mut inner = self.inner.lock();
        if pkt.stream_epoch == 0 {
            pkt.stream_epoch = inner.stream_epoch;
        }
        if inner.mark_next_discontinuity && (pkt.track_kind != MediaTrackKind::Video || pkt.is_keyframe) {
            pkt.discontinuity = true;
            inner.mark_next_discontinuity = false;
        }

        let pkt_bytes = pkt.data.len() as u64;
        inner.gop_cache.push(&pkt);
        let fallback_cfg = inner.gop_cache.codec_config();

        let mut sent_bytes: u64 = 0;
        for q_arc in inner.consumers.values() {
            sent_bytes += q_arc.lock().enqueue(&pkt, &fallback_cfg) as u64;
        }
        self.published_packets.fetch_add(1, Ordering::Relaxed);
        self.rx_bytes_total.fetch_add(pkt_bytes, Ordering::Relaxed);
        if sent_bytes > 0 {
            self.tx_bytes_total.fetch_add(sent_bytes, Ordering::Relaxed);
        }
        let now_ms = self.started_at.elapsed().as_millis() as u64;
        self.last_packet_ms_plus1.store(now_ms + 1, Ordering::Relaxed);
    }

    pub fn record_transport_activity(&self, bytes: u64) {
        self.published_packets.fetch_add(1, Ordering::Relaxed);
        self.rx_bytes_total.fetch_add(bytes, Ordering::Relaxed);
        let now_ms = self.started_at.elapsed().as_millis() as u64;
        self.last_packet_ms_plus1.store(now_ms + 1, Ordering::Relaxed);
    }

    pub fn metrics(&self) -> HubMetrics {
        let inner = self.inner.lock();
        let mut total_dropped = 0u64;
        for q_arc in inner.consumers.values() {
            total_dropped += q_arc.lock().dropped_packets;
        }
        let last_plus1 = self.last_packet_ms_plus1.load(Ordering::Relaxed);
        let last_packet_age_ms = if last_plus1 == 0 {
            None
        } else {
            let now_ms = self.started_at.elapsed().as_millis() as u64;
            Some(now_ms.saturating_sub(last_plus1 - 1))
        };
        HubMetrics {
            source_id: self.source_id.to_string(),
            stream_epoch: inner.stream_epoch,
            reconnect_count: inner.reconnect_count,
            published_packets: self.published_packets.load(Ordering::Relaxed),
            rx_bytes_total: self.rx_bytes_total.load(Ordering::Relaxed),
            tx_bytes_total: self.tx_bytes_total.load(Ordering::Relaxed),
            last_packet_age_ms,
            consumer_count: inner.consumers.len(),
            total_dropped_packets: total_dropped,
            gop_cached_packets: inner.gop_cache.len(),
        }
    }
}
