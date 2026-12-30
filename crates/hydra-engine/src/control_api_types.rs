//! DTO types for the local Control Plane API.

use serde::{Deserialize, Serialize};

use crate::rtsp::ingest_metrics::IngestMetricsSnapshot;

#[derive(Debug, Deserialize)]
pub struct StartSessionRequest {
    pub source_id: String,
    #[serde(default)]
    pub tenant_id: String,
    #[serde(default)]
    pub kind: String,
    #[serde(default)]
    pub codec: String,
    #[serde(default)]
    pub host_ip: String,
    #[serde(default)]
    pub port: u16,
    #[serde(default)]
    pub path: String,
    #[serde(default)]
    pub username: String,
    #[serde(default)]
    pub secret: String,
}

#[derive(Debug, Deserialize)]
pub struct RegisterConsumerRequest {
    pub consumer_id: String,
    pub representation: String, // "compressed" | "decoded"
    #[serde(default)]
    pub pixel_format: String,
    #[serde(default)]
    pub width: u32,
    #[serde(default)]
    pub height: u32,
    #[serde(default)]
    pub target_fps: f64,
}

#[derive(Debug, Serialize)]
pub struct ConsumerHandleResponse {
    pub consumer_id: String,
    pub source_id: String,
    pub representation: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub shm_key: Option<String>,
}

#[derive(Debug, Serialize)]
pub struct SessionMetricsResponse {
    pub source_id: String,
    pub codec: String,
    pub health: String,
    pub stream_epoch: u64,
    pub reconnect_count: u64,
    pub published_packets: u64,
    pub dropped_packets_total: u64,
    pub rx_bytes_total: u64,
    pub tx_bytes_total: u64,
    pub ingest_fps: f64,
    pub ingest_bitrate_kbps: f64,
    pub egress_bitrate_kbps: f64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub last_packet_age_ms: Option<u64>,
    pub decoder_active: bool,
    pub compressed_consumers: usize,
    pub decoded_consumers: usize,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub rtsp_ingest: Option<IngestMetricsSnapshot>,
}
