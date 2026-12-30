//! RTMP connection handler and session lifecycle management

use std::collections::HashMap;
use std::net::SocketAddr;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use tokio::net::{TcpListener, TcpStream};

use crate::gateway::AsyncStreamGateway;
use crate::reconnect::{LowBitrateWatchdog, CONNECT_HANDSHAKE_TIMEOUT, READ_TIMEOUT};
use crate::server::StreamRegistry;
use crate::shm::ShmWriter;

use super::amf::handle_amf0_command;
use super::chunk::*;
use super::handshake::rtmp_handshake;
use super::video::handle_video_message;

pub struct RtmpServer {
    addr: SocketAddr,
    registry: Arc<StreamRegistry>,
    is_running: Arc<AtomicBool>,
    allowed_keys: Arc<Vec<String>>,
}

impl RtmpServer {
    pub fn new(addr: SocketAddr, registry: Arc<StreamRegistry>) -> Self {
        Self {
            addr,
            registry,
            is_running: Arc::new(AtomicBool::new(true)),
            allowed_keys: Arc::new(Vec::new()),
        }
    }

    pub fn with_publish_keys(mut self, keys: Vec<String>) -> Self {
        self.allowed_keys = Arc::new(keys.into_iter().filter(|k| !k.trim().is_empty()).collect());
        self
    }

    pub fn shutdown(&self) {
        self.is_running.store(false, Ordering::SeqCst);
    }

    pub async fn run(&self) -> Result<(), std::io::Error> {
        let listener = TcpListener::bind(self.addr).await?;
        println!("🚀 [Hydra RTMP Ingest] Listening for RTMP push on rtmp://{}", self.addr);

        while self.is_running.load(Ordering::Relaxed) {
            match listener.accept().await {
                Ok((stream, peer_addr)) => {
                    let reg = Arc::clone(&self.registry);
                    let keys = Arc::clone(&self.allowed_keys);
                    tokio::spawn(async move {
                        if let Err(e) = handle_rtmp_connection_with_keys(stream, peer_addr, reg, keys).await {
                            eprintln!("⚠️ [Hydra RTMP] Connection error from {}: {}", peer_addr, e);
                        }
                    });
                }
                Err(e) => {
                    if !self.is_running.load(Ordering::Relaxed) {
                        break;
                    }
                    eprintln!("⚠️ [Hydra RTMP] Accept error: {}", e);
                    tokio::time::sleep(Duration::from_millis(50)).await;
                }
            }
        }
        Ok(())
    }
}

pub struct RtmpSessionState {
    pub in_chunk_size: usize,
    pub out_chunk_size: usize,
    pub chunk_states: HashMap<u32, ChunkStreamState>,
    pub stream_id: Option<String>,
    pub authorized: bool,
    pub cached_seq_header: Option<Vec<u8>>,
    pub shm_writer: Option<ShmWriter>,
    pub gateway: Option<Arc<AsyncStreamGateway>>,
    pub frame_seq: u64,
}

impl RtmpSessionState {
    pub fn new() -> Self {
        Self {
            in_chunk_size: RTMP_DEFAULT_CHUNK_SIZE,
            out_chunk_size: RTMP_SERVER_OUT_CHUNK_SIZE,
            chunk_states: HashMap::new(),
            stream_id: None,
            authorized: false,
            cached_seq_header: None,
            shm_writer: None,
            gateway: None,
            frame_seq: 0,
        }
    }
}

pub async fn handle_rtmp_connection(
    stream: TcpStream,
    peer_addr: SocketAddr,
    registry: Arc<StreamRegistry>,
) -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    handle_rtmp_connection_with_keys(stream, peer_addr, registry, Arc::new(Vec::new())).await
}

pub async fn handle_rtmp_connection_with_keys(
    mut stream: TcpStream,
    peer_addr: SocketAddr,
    registry: Arc<StreamRegistry>,
    allowed_keys: Arc<Vec<String>>,
) -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    tokio::time::timeout(CONNECT_HANDSHAKE_TIMEOUT, rtmp_handshake(&mut stream))
        .await
        .map_err(|_| "RTMP handshake timeout")??;

    let mut state = RtmpSessionState::new();
    let mut stream_id_resolved = String::new();
    let mut watchdog = LowBitrateWatchdog::default_at(Instant::now());

    loop {
        let msg = match tokio::time::timeout(
            READ_TIMEOUT,
            read_rtmp_message(&mut stream, &mut state.chunk_states, state.in_chunk_size),
        )
        .await
        {
            Ok(Ok(Some(m))) => m,
            Ok(Ok(None)) => break,
            Ok(Err(e)) => return Err(e.into()),
            Err(_) => {
                eprintln!("⚠️ [Hydra RTMP] Read timeout (stale publisher) from {}", peer_addr);
                break;
            }
        };

        match msg.msg_type_id {
            MSG_SET_CHUNK_SIZE => {
                if msg.payload.len() >= 4 {
                    let new_size = u32::from_be_bytes(msg.payload[0..4].try_into()?) as usize;
                    if new_size > 0 {
                        state.in_chunk_size = new_size;
                    }
                }
            }
            MSG_AMF0_COMMAND => {
                handle_amf0_command(&mut stream, &mut state, &msg, &registry, &allowed_keys).await?;
                if let Some(ref sid) = state.stream_id {
                    if stream_id_resolved.is_empty() {
                        stream_id_resolved = sid.clone();
                    }
                }
            }
            MSG_VIDEO => {
                if !state.authorized {
                    return Err("unauthorized RTMP video frame before publish".into());
                }
                if watchdog.record_bytes(msg.payload.len(), Instant::now()) {
                    eprintln!("⚠️ [Hydra RTMP] Degraded bitrate (<1 KB/s for 10s) from {}", peer_addr);
                    break;
                }
                handle_video_message(&mut state, &msg)?;
            }
            _ => {}
        }
    }

    if !stream_id_resolved.is_empty() {
        println!("🛑 [Hydra RTMP] Publisher disconnected from '{}' ({})", stream_id_resolved, peer_addr);
        if let Some(ref gw) = state.gateway {
            registry.unregister_if_gateway_matches(&stream_id_resolved, gw);
        } else {
            registry.unregister(&stream_id_resolved);
        }
    }
    Ok(())
}
