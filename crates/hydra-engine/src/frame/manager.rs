//! HydraFrameManager: on-demand shared decoding per (source_id, pixel_format).
//! - Guarantees 1 single CodecAdapter + 1 SHM v2 per active representation across N consumers.
//! - Uses `idle_token: u64` on the configurable idle grace timer (default 5s) so stale timers
//!   never tear down a reactivated pipeline.
//! - Validates `generation` on publish to prevent stale callbacks from writing after resolution rollover.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::{Duration, Instant};

use parking_lot::Mutex;

use crate::codecs::{CodecAdapter, CodecError, DecoderConfig};
use crate::media::types::{CodecKind, CompressedPacket, PixelFormat};
use crate::shm_v2::{ShmV2Error, ShmV2Writer, DEFAULT_V2_SLOTS, FRAME_FLAG_DISCONTINUITY, FRAME_FLAG_KEYFRAME};

#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct FramePipelineKey {
    pub source_id: String,
    pub pixel_format: PixelFormat,
}

#[derive(Debug, Clone)]
pub struct FramePipelineHandle {
    pub key: FramePipelineKey,
    pub consumer_id: String,
    pub shm_key: String,
    pub generation: u32,
    pub width: u32,
    pub height: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PipelineMetrics {
    pub source_id: String,
    pub shm_key: String,
    pub generation: u32,
    pub active_consumers: usize,
    pub decoded_frames: u64,
    pub writer_dropped_frames: u64,
    pub idle_grace_active: bool,
    pub width: u32,
    pub height: u32,
}

struct PipelineEntry {
    key: FramePipelineKey,
    codec: CodecKind,
    width: u32,
    height: u32,
    generation: u32,
    stream_epoch: u64,
    shm_key: String,
    decoder: Box<dyn CodecAdapter>,
    writer: ShmV2Writer,
    consumers: HashSet<String>,
    decoded_frames: u64,
    idle_token: u64,
    idle_deadline: Option<Instant>,
}

pub struct HydraFrameManager {
    idle_grace: Duration,
    inner: Mutex<HashMap<FramePipelineKey, PipelineEntry>>,
    decoder_factory: Arc<dyn Fn() -> Box<dyn CodecAdapter> + Send + Sync>,
}

impl HydraFrameManager {
    pub fn new(
        idle_grace: Duration,
        decoder_factory: Arc<dyn Fn() -> Box<dyn CodecAdapter> + Send + Sync>,
    ) -> Self {
        Self {
            idle_grace,
            inner: Mutex::new(HashMap::new()),
            decoder_factory,
        }
    }

    /// Registers a decoded consumer, reusing an existing decoder+SHM when (source_id, pixel_format) matches.
    pub fn register_consumer(
        &self,
        source_id: &str,
        codec: CodecKind,
        pixel_format: PixelFormat,
        width: u32,
        height: u32,
        extradata: Vec<u8>,
        consumer_id: &str,
    ) -> Result<FramePipelineHandle, String> {
        let key = FramePipelineKey {
            source_id: source_id.to_string(),
            pixel_format,
        };
        let mut map = self.inner.lock();

        if let Some(entry) = map.get_mut(&key) {
            entry.idle_token += 1;
            entry.idle_deadline = None;
            entry.consumers.insert(consumer_id.to_string());
            return Ok(FramePipelineHandle {
                key,
                consumer_id: consumer_id.to_string(),
                shm_key: entry.shm_key.clone(),
                generation: entry.generation,
                width: entry.width,
                height: entry.height,
            });
        }

        let mut decoder = (self.decoder_factory)();
        decoder
            .configure(&DecoderConfig {
                codec,
                extradata,
                output_format: pixel_format,
                target_width: Some(width),
                target_height: Some(height),
            })
            .map_err(|e| e.to_string())?;

        let generation = 1u32;
        let shm_key = make_shm_key(source_id, pixel_format, width, height, generation);
        let writer = ShmV2Writer::create(&shm_key, width, height, pixel_format, DEFAULT_V2_SLOTS, generation)
            .map_err(|e| format!("{:?}", e))?;

        let mut consumers = HashSet::new();
        consumers.insert(consumer_id.to_string());

        map.insert(
            key.clone(),
            PipelineEntry {
                key: key.clone(),
                codec,
                width,
                height,
                generation,
                stream_epoch: 1,
                shm_key: shm_key.clone(),
                decoder,
                writer,
                consumers,
                decoded_frames: 0,
                idle_token: 0,
                idle_deadline: None,
            },
        );

        Ok(FramePipelineHandle {
            key,
            consumer_id: consumer_id.to_string(),
            shm_key,
            generation,
            width,
            height,
        })
    }

    /// Removes a consumer. When the last consumer exits, returns `(key, idle_token)` for the idle grace timer.
    pub fn unregister_consumer(&self, key: &FramePipelineKey, consumer_id: &str) -> Option<u64> {
        let mut map = self.inner.lock();
        let entry = map.get_mut(key)?;
        entry.consumers.remove(consumer_id);
        if entry.consumers.is_empty() {
            entry.idle_token += 1;
            entry.idle_deadline = Some(Instant::now() + self.idle_grace);
            return Some(entry.idle_token);
        }
        None
    }

    /// Closes and removes a pipeline ONLY if its `idle_token` still matches and it has zero consumers.
    pub fn try_expire_idle(&self, key: &FramePipelineKey, expected_token: u64) -> bool {
        let mut map = self.inner.lock();
        let should_remove = map
            .get(key)
            .map(|e| e.consumers.is_empty() && e.idle_token == expected_token)
            .unwrap_or(false);
        if should_remove {
            if let Some(entry) = map.remove(key) {
                entry.writer.close_and_unlink();
                return true;
            }
        }
        false
    }

    /// Feeds a CompressedPacket into the shared decoder for `expected_generation`.
    /// Stale generation calls are safely dropped. Handles StreamEpoch reset and resolution rollover.
    pub fn push_packet(
        &self,
        key: &FramePipelineKey,
        expected_generation: u32,
        pkt: &CompressedPacket,
    ) -> Result<Option<String>, String> {
        let mut map = self.inner.lock();
        let entry = map.get_mut(key).ok_or_else(|| "pipeline not found".to_string())?;
        if entry.generation != expected_generation {
            return Ok(None);
        }

        // StreamEpoch change -> reset decoder so stale frames never mix with the new epoch.
        if pkt.stream_epoch > entry.stream_epoch {
            entry.stream_epoch = pkt.stream_epoch;
            entry.decoder.reset().map_err(|e: CodecError| e.to_string())?;
        }

        let frames = entry.decoder.push_packet(pkt).map_err(|e| e.to_string())?;
        let mut new_shm_key = None;

        for f in frames {
            if f.stream_epoch < entry.stream_epoch {
                continue;
            }
            let mut flags = if pkt.is_keyframe { FRAME_FLAG_KEYFRAME } else { 0 };
            if f.discontinuity {
                flags |= FRAME_FLAG_DISCONTINUITY;
            }

            // Resolution change -> rollover to new SHM v2 generation and close/unlink the old one.
            if f.width != entry.width || f.height != entry.height {
                let next_gen = entry.generation + 1;
                let next_key = make_shm_key(&entry.key.source_id, entry.key.pixel_format, f.width, f.height, next_gen);
                let new_writer = ShmV2Writer::create(&next_key, f.width, f.height, f.pixel_format, DEFAULT_V2_SLOTS, next_gen)
                    .map_err(|e: ShmV2Error| format!("{:?}", e))?;
                let old_writer = std::mem::replace(&mut entry.writer, new_writer);
                old_writer.close_and_unlink();

                entry.generation = next_gen;
                entry.width = f.width;
                entry.height = f.height;
                entry.shm_key = next_key.clone();
                flags |= FRAME_FLAG_DISCONTINUITY;
                new_shm_key = Some(next_key);
            }

            if entry
                .writer
                .write_frame(f.pts, f.dts, f.timebase, f.timestamp_us, f.stream_epoch, flags, &f.data)
                .map_err(|e| format!("{:?}", e))?
                .is_some()
            {
                entry.decoded_frames += 1;
            }
        }
        let _ = entry.codec;
        Ok(new_shm_key)
    }

    pub fn active_pipeline_count(&self) -> usize {
        self.inner.lock().len()
    }

    pub fn metrics(&self, key: &FramePipelineKey) -> Option<PipelineMetrics> {
        let map = self.inner.lock();
        let e = map.get(key)?;
        Some(PipelineMetrics {
            source_id: e.key.source_id.clone(),
            shm_key: e.shm_key.clone(),
            generation: e.generation,
            active_consumers: e.consumers.len(),
            decoded_frames: e.decoded_frames,
            writer_dropped_frames: e.writer.writer_dropped_frames(),
            idle_grace_active: e.idle_deadline.is_some(),
            width: e.width,
            height: e.height,
        })
    }
}

fn make_shm_key(source_id: &str, format: PixelFormat, width: u32, height: u32, generation: u32) -> String {
    let fmt = match format {
        PixelFormat::Rgb24 => "rgb24",
        PixelFormat::Bgr24 => "bgr24",
        PixelFormat::Nv12 => "nv12",
    };
    format!("{}_{}_{}x{}_g{}", source_id, fmt, width, height, generation)
}
