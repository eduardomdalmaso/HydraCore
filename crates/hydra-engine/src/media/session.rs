//! HydraMedia MediaSession: owns 1 single ingest pipeline (protocol-agnostic normalizer + CompressedMediaHub).
//! Guarantees zero decoder instantiation when serving only compressed passthrough consumers.

use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Instant;

use parking_lot::Mutex;

use crate::codecs::h264::H264Normalizer;
use crate::codecs::h265::H265Normalizer;
use crate::codecs::{BitstreamNormalizer, CodecError};
use crate::media::hub::{CompressedMediaHub, CompressedSubscriber, HubMetrics};
use crate::media::types::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, Timebase};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SessionSnapshot {
    pub source_id: String,
    pub codec: CodecKind,
    pub decoder_active: bool,
    pub hub: HubMetrics,
}

pub struct MediaSession {
    source_id: Arc<str>,
    codec: CodecKind,
    normalizer: Mutex<Box<dyn BitstreamNormalizer>>,
    hub: Arc<CompressedMediaHub>,
    seq_counter: AtomicU64,
    published_video_units: AtomicU64,
    started_at: Instant,
    decoder_active: AtomicBool,
}

impl MediaSession {
    pub fn new(source_id: impl Into<Arc<str>>, codec: CodecKind) -> Result<Arc<Self>, CodecError> {
        let sid: Arc<str> = source_id.into();
        let normalizer: Box<dyn BitstreamNormalizer> = match codec {
            CodecKind::H264 => Box::new(H264Normalizer::new()),
            CodecKind::H265 => Box::new(H265Normalizer::new()),
            other => return Err(CodecError::UnsupportedCodec(other)),
        };
        Ok(Arc::new(Self {
            hub: CompressedMediaHub::new(Arc::clone(&sid)),
            source_id: sid,
            codec,
            normalizer: Mutex::new(normalizer),
            seq_counter: AtomicU64::new(0),
            published_video_units: AtomicU64::new(0),
            started_at: Instant::now(),
            decoder_active: AtomicBool::new(false),
        }))
    }

    pub fn configure_extradata(&self, extradata: &[u8]) -> Result<(), CodecError> {
        self.normalizer.lock().configure_extradata(extradata)
    }

    pub fn subscribe_compressed(
        &self,
        consumer_id: impl Into<String>,
        queue_capacity: usize,
    ) -> CompressedSubscriber {
        self.hub.subscribe(consumer_id, queue_capacity)
    }

    /// Normalizes an incoming raw video unit (RTSP Annex-B or RTMP AVCC) and fans it out to all consumers.
    pub fn push_video_unit(
        &self,
        raw_unit: &[u8],
        avcc_framed: bool,
        pts: i64,
        dts: i64,
        duration: i64,
        timebase: Timebase,
    ) -> Result<bool, CodecError> {
        let seq = self.seq_counter.fetch_add(1, Ordering::Relaxed) + 1;
        let epoch = self.hub.current_epoch();
        let pkt_opt = self.normalizer.lock().normalize_unit(
            &self.source_id,
            raw_unit,
            avcc_framed,
            pts,
            dts,
            duration,
            timebase,
            seq,
            epoch,
            false,
        )?;
        if let Some(pkt) = pkt_opt {
            self.hub.publish(pkt);
            self.published_video_units.fetch_add(1, Ordering::Relaxed);
            return Ok(true);
        }
        Ok(false)
    }

    /// Publishes an audio or auxiliary data packet directly into the hub using its track-specific drop policy.
    pub fn push_auxiliary_packet(
        &self,
        track_kind: MediaTrackKind,
        codec: CodecKind,
        payload_format: PayloadFormat,
        pts: i64,
        dts: i64,
        duration: i64,
        timebase: Timebase,
        data: Vec<u8>,
    ) {
        let seq = self.seq_counter.fetch_add(1, Ordering::Relaxed) + 1;
        let epoch = self.hub.current_epoch();
        let pkt = CompressedPacket {
            source_id: Arc::clone(&self.source_id),
            track_kind,
            codec,
            payload_format,
            codec_config: None,
            pts,
            dts,
            duration,
            timebase,
            timestamp_us: timebase.to_microseconds(pts),
            is_keyframe: track_kind == MediaTrackKind::Audio,
            is_corrupted: false,
            sequence: seq,
            stream_epoch: epoch,
            discontinuity: false,
            data: data.into(),
        };
        self.hub.publish(pkt);
    }

    /// Called when upstream camera reconnects: advances StreamEpoch, resets parameter cache, preserves consumers.
    pub fn on_upstream_reconnect(&self) -> u64 {
        self.normalizer.lock().reset();
        self.hub.begin_new_epoch()
    }

    pub fn hub(&self) -> Arc<CompressedMediaHub> {
        Arc::clone(&self.hub)
    }

    pub fn decoder_active(&self) -> bool {
        self.decoder_active.load(Ordering::Acquire)
    }

    pub fn set_decoder_active(&self, active: bool) {
        self.decoder_active.store(active, Ordering::Release);
    }

    pub fn codec_name(&self) -> &'static str {
        match self.codec {
            CodecKind::H264 => "h264",
            CodecKind::H265 => "h265",
            CodecKind::Aac => "aac",
            CodecKind::Opus => "opus",
            CodecKind::Unknown => "unknown",
        }
    }

    pub fn ingest_fps(&self) -> f64 {
        let count = self.published_video_units.load(Ordering::Relaxed);
        let elapsed = self.started_at.elapsed().as_secs_f64();
        if count == 0 || elapsed <= 0.0 {
            return 0.0;
        }
        ((count as f64 / elapsed) * 100.0).round() / 100.0
    }

    pub fn bitrate_kbps(&self, total_bytes: u64) -> f64 {
        let elapsed = self.started_at.elapsed().as_secs_f64();
        if total_bytes == 0 || elapsed <= 0.0 {
            return 0.0;
        }
        (((total_bytes as f64) * 8.0 / 1024.0) / elapsed * 100.0).round() / 100.0
    }

    pub fn record_transport_activity(&self, bytes: u64) {
        self.hub.record_transport_activity(bytes);
    }

    pub fn health_status(&self, last_packet_age_ms: Option<u64>) -> &'static str {
        match last_packet_age_ms {
            Some(age) if age <= 5_000 => "healthy",
            Some(age) if age <= 15_000 => "degraded",
            _ => "unhealthy",
        }
    }

    pub fn snapshot(&self) -> SessionSnapshot {
        SessionSnapshot {
            source_id: self.source_id.to_string(),
            codec: self.codec,
            decoder_active: self.decoder_active(),
            hub: self.hub.metrics(),
        }
    }
}
