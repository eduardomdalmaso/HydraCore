//! Thread-safe StreamRegistry managing active stream gateways and SHM attachment.

use std::collections::HashMap;
use std::sync::Arc;
use parking_lot::RwLock;

use crate::gateway::AsyncStreamGateway;
use crate::shm::ShmReader;
use crate::transcode::TranscodePool;
use crate::transport::{BroadcastHub, FramePayload, BIT_WEBSOCKET};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StreamCodec {
    H264,
    H265,
}

pub struct StreamEntry {
    pub stream_id: String,
    pub codec: StreamCodec,
    pub gateway: Arc<AsyncStreamGateway>,
}

/// Registry storing active stream gateways and transcoder pool.
pub struct StreamRegistry {
    streams: RwLock<HashMap<String, Arc<StreamEntry>>>,
    transcode_pool: Arc<TranscodePool>,
}

impl StreamRegistry {
    pub fn new() -> Self {
        Self {
            streams: RwLock::new(HashMap::new()),
            transcode_pool: Arc::new(TranscodePool::new()),
        }
    }

    pub fn register(&self, stream_id: &str, codec: StreamCodec, gateway: Arc<AsyncStreamGateway>) {
        let entry = Arc::new(StreamEntry {
            stream_id: stream_id.to_string(),
            codec,
            gateway,
        });
        self.streams.write().insert(stream_id.to_string(), entry);
    }

    pub fn unregister(&self, stream_id: &str) {
        self.streams.write().remove(stream_id);
    }

    pub fn unregister_if_gateway_matches(&self, stream_id: &str, gateway: &Arc<AsyncStreamGateway>) {
        let mut map = self.streams.write();
        if let Some(entry) = map.get(stream_id) {
            if Arc::ptr_eq(&entry.gateway, gateway) {
                map.remove(stream_id);
            }
        }
    }

    pub fn get(&self, stream_id: &str) -> Option<Arc<StreamEntry>> {
        if let Some(entry) = self.streams.read().get(stream_id).cloned() {
            return Some(entry);
        }
        self.try_attach_shm(stream_id)
    }

    fn try_attach_shm(&self, stream_id: &str) -> Option<Arc<StreamEntry>> {
        let mut reader = ShmReader::open(stream_id).ok()?;
        let hub = Arc::new(BroadcastHub::new(64));
        let gateway = Arc::new(AsyncStreamGateway::new(hub, 64));
        self.register(stream_id, StreamCodec::H264, gateway.clone());
        let sid = stream_id.to_string();
        let gw_clone = gateway.clone();
        tokio::task::spawn_blocking(move || {
            let mut buf = Vec::with_capacity(65536);
            loop {
                match reader.wait_and_read_frame(&mut buf, Some(std::time::Duration::from_millis(500))) {
                    Ok(Some(meta)) => {
                        let payload = FramePayload::new_host(
                            meta.sequence,
                            meta.timestamp_us,
                            reader.header().width,
                            reader.header().height,
                            reader.header().format,
                            BIT_WEBSOCKET,
                            buf.clone(),
                        );
                        if gw_clone.dispatch_frame(payload, meta.flags).is_err() {
                            break;
                        }
                    }
                    Ok(None) => {
                        if !std::path::Path::new(&format!("/dev/shm/hydra_{}", sid)).exists() {
                            break;
                        }
                    }
                    Err(_) => break,
                }
            }
            let _ = sid;
        });
        self.streams.read().get(stream_id).cloned()
    }

    pub fn transcode_pool(&self) -> Arc<TranscodePool> {
        self.transcode_pool.clone()
    }
}

impl Default for StreamRegistry {
    fn default() -> Self {
        Self::new()
    }
}
