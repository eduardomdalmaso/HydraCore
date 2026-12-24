//! Marco 1 integration tests (Etapas 3.0 + 3.1 + 3.2):
//! Proves 1 ingest -> N compressed consumers WITHOUT decoder, full GOP replay,
//! GOP-aware drop for slow video consumers, separate audio drop policy,
//! StreamEpoch reconnect continuity, RTSP/RTMP H.264 equivalence, H.265 VPS/SPS/PPS, and MockDecoder.

use hydra_engine::codecs::mock_decoder::MockDecoder;
use hydra_engine::codecs::{CodecAdapter, DecoderBackendKind, DecoderConfig};
use hydra_engine::media::{
    CodecKind, MediaSession, MediaTrackKind, PayloadFormat, PixelFormat, Timebase,
};

fn h264_sps_pps() -> Vec<u8> {
    vec![
        0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xE0, 0x1F, // SPS
        0x00, 0x00, 0x00, 0x01, 0x68, 0xCE, 0x3C, 0x80, // PPS
    ]
}

fn h264_idr(marker: u8) -> Vec<u8> {
    vec![0x00, 0x00, 0x00, 0x01, 0x65, 0x88, marker, 0x01]
}

fn h264_delta(marker: u8) -> Vec<u8> {
    vec![0x00, 0x00, 0x00, 0x01, 0x41, 0x9A, marker, 0x02]
}

#[test]
fn test_single_ingest_three_compressed_consumers_without_decoder_and_gop_replay() {
    let session = MediaSession::new("cam_rtsp_01", CodecKind::H264).unwrap();
    session.configure_extradata(&h264_sps_pps()).unwrap();

    let c1 = session.subscribe_compressed("wsp_1", 16);
    let c2 = session.subscribe_compressed("rtsp_relay", 16);

    // Push IDR + 2 deltas with B-frame PTS != DTS
    assert!(session.push_video_unit(&h264_idr(1), false, 90_000, 87_000, 3_000, Timebase::RTP_90KHZ).unwrap());
    assert!(session.push_video_unit(&h264_delta(2), false, 96_000, 90_000, 3_000, Timebase::RTP_90KHZ).unwrap());
    assert!(session.push_video_unit(&h264_delta(3), false, 93_000, 93_000, 3_000, Timebase::RTP_90KHZ).unwrap());

    // Zero decoder must be active for compressed-only consumers
    assert!(!session.decoder_active());

    // Late joiner (3rd consumer) receives full cached GOP (keyframe + 2 deltas + matching CodecConfig)
    let c3 = session.subscribe_compressed("recorder", 16);
    let mut c3_pkts = Vec::new();
    while let Some(p) = c3.try_recv() {
        c3_pkts.push(p);
    }
    assert_eq!(c3_pkts.len(), 3);
    assert!(c3_pkts[0].is_keyframe);
    assert_eq!(c3_pkts[0].codec_config.as_deref(), Some(h264_sps_pps().as_slice()));
    assert_eq!(c3_pkts[0].pts, 90_000);
    assert_eq!(c3_pkts[0].dts, 87_000);
    assert_eq!(c3_pkts[0].duration, 3_000);
    assert_eq!(c3_pkts[0].timebase, Timebase::RTP_90KHZ);
    assert_eq!(c3_pkts[1].pts, 96_000);
    assert_eq!(c3_pkts[1].dts, 90_000);

    // c1 and c2 both received all 3 packets independently
    for c in [&c1, &c2] {
        let mut count = 0;
        while c.try_recv().is_some() {
            count += 1;
        }
        assert_eq!(count, 3);
        assert_eq!(c.stats().dropped_packets, 0);
    }
}

#[test]
fn test_slow_video_consumer_drops_to_next_keyframe_without_blocking_healthy_consumers() {
    let session = MediaSession::new("cam_backpressure", CodecKind::H264).unwrap();
    session.configure_extradata(&h264_sps_pps()).unwrap();

    let fast = session.subscribe_compressed("fast", 32);
    let slow = session.subscribe_compressed("slow", 2); // tiny queue capacity=2

    // Push IDR + 5 deltas (overflows `slow`, never blocks `fast`)
    session.push_video_unit(&h264_idr(1), false, 0, 0, 3_000, Timebase::RTP_90KHZ).unwrap();
    for i in 1..=5 {
        session.push_video_unit(&h264_delta(i), false, i as i64 * 3_000, i as i64 * 3_000, 3_000, Timebase::RTP_90KHZ).unwrap();
    }

    // Fast consumer has 0 drops and all 6 packets
    let mut fast_count = 0;
    while fast.try_recv().is_some() {
        fast_count += 1;
    }
    assert_eq!(fast_count, 6);
    assert_eq!(fast.stats().dropped_packets, 0);

    // Slow consumer dropped deltas and is awaiting next keyframe
    assert!(slow.stats().dropped_packets > 0);
    assert!(slow.stats().awaiting_keyframe);

    // Drain slow's old queued items, then push a new keyframe -> recovers with discontinuity + codec_config
    while slow.try_recv().is_some() {}
    session.push_video_unit(&h264_idr(9), false, 30_000, 30_000, 3_000, Timebase::RTP_90KHZ).unwrap();

    let recovered = slow.try_recv().expect("expected recovery keyframe");
    assert!(recovered.is_keyframe);
    assert!(recovered.discontinuity);
    assert_eq!(recovered.codec_config.as_deref(), Some(h264_sps_pps().as_slice()));
    assert!(!slow.stats().awaiting_keyframe);
}

#[test]
fn test_audio_uses_separate_drop_oldest_policy() {
    let session = MediaSession::new("cam_av", CodecKind::H264).unwrap();
    let sub = session.subscribe_compressed("audio_reader", 2);

    for i in 1..=4 {
        session.push_auxiliary_packet(
            MediaTrackKind::Audio,
            CodecKind::Aac,
            PayloadFormat::Raw,
            i * 1_024,
            i * 1_024,
            1_024,
            Timebase { num: 1, den: 48_000 },
            vec![i as u8; 8],
        );
    }

    // Queue kept newest 2 audio packets with discontinuity marked, without locking out audio
    let p1 = sub.try_recv().expect("audio packet 1");
    let p2 = sub.try_recv().expect("audio packet 2");
    assert_eq!(p1.pts, 3 * 1_024);
    assert!(p1.discontinuity);
    assert_eq!(p2.pts, 4 * 1_024);
    assert_eq!(sub.stats().dropped_packets, 2);
}

#[test]
fn test_upstream_reconnect_increments_stream_epoch_and_keeps_consumers() {
    let session = MediaSession::new("cam_reconnect", CodecKind::H264).unwrap();
    session.configure_extradata(&h264_sps_pps()).unwrap();
    let sub = session.subscribe_compressed("player", 16);

    session.push_video_unit(&h264_idr(1), false, 1_000, 1_000, 3_000, Timebase::RTP_90KHZ).unwrap();
    let p1 = sub.try_recv().unwrap();
    assert_eq!(p1.stream_epoch, 1);

    // Camera reconnects -> epoch 2
    let new_epoch = session.on_upstream_reconnect();
    assert_eq!(new_epoch, 2);
    session.configure_extradata(&h264_sps_pps()).unwrap();

    // Delta before first keyframe of epoch 2 is dropped; keyframe of epoch 2 arrives with discontinuity=true
    session.push_video_unit(&h264_delta(2), false, 4_000, 4_000, 3_000, Timebase::RTP_90KHZ).unwrap();
    assert!(sub.try_recv().is_none());

    session.push_video_unit(&h264_idr(3), false, 7_000, 7_000, 3_000, Timebase::RTP_90KHZ).unwrap();
    let p2 = sub.try_recv().expect("expected post-reconnect keyframe");
    assert_eq!(p2.stream_epoch, 2);
    assert!(p2.discontinuity);
    assert_eq!(session.snapshot().hub.reconnect_count, 1);
}

#[test]
fn test_rtsp_annexb_and_rtmp_avcc_produce_equivalent_compressed_packets() {
    let idr_nal = vec![0x65, 0x88, 0xAB, 0xCD];
    let mut annexb = vec![0x00, 0x00, 0x00, 0x01];
    annexb.extend_from_slice(&idr_nal);

    let mut avcc = (idr_nal.len() as u32).to_be_bytes().to_vec();
    avcc.extend_from_slice(&idr_nal);

    let rtsp_session = MediaSession::new("cam_eq", CodecKind::H264).unwrap();
    let rtmp_session = MediaSession::new("cam_eq", CodecKind::H264).unwrap();
    let s1 = rtsp_session.subscribe_compressed("c1", 8);
    let s2 = rtmp_session.subscribe_compressed("c2", 8);

    rtsp_session.push_video_unit(&annexb, false, 10_000, 10_000, 3_000, Timebase::RTP_90KHZ).unwrap();
    rtmp_session.push_video_unit(&avcc, true, 10_000, 10_000, 3_000, Timebase::RTP_90KHZ).unwrap();

    let p1 = s1.try_recv().unwrap();
    let p2 = s2.try_recv().unwrap();
    assert_eq!(p1.payload_format, PayloadFormat::AnnexB);
    assert_eq!(p2.payload_format, PayloadFormat::AnnexB);
    assert_eq!(p1.data.as_ref(), p2.data.as_ref());
    assert_eq!(p1.is_keyframe, p2.is_keyframe);
}

#[test]
fn test_h265_normalizer_and_mock_decoder_contract() {
    let hevc_cfg = vec![
        0x00, 0x00, 0x00, 0x01, 0x40, 0x01, 0xAA, // VPS (type 32)
        0x00, 0x00, 0x00, 0x01, 0x42, 0x01, 0xBB, // SPS (type 33)
        0x00, 0x00, 0x00, 0x01, 0x44, 0x01, 0xCC, // PPS (type 34)
    ];
    let hevc_idr = vec![0x00, 0x00, 0x00, 0x01, 0x26, 0x01, 0x11, 0x22]; // IDR_W_RADL (type 19)

    let session = MediaSession::new("cam_hevc", CodecKind::H265).unwrap();
    session.configure_extradata(&hevc_cfg).unwrap();
    let sub = session.subscribe_compressed("c_hevc", 8);
    session.push_video_unit(&hevc_idr, false, 90_000, 87_000, 3_000, Timebase::RTP_90KHZ).unwrap();

    let pkt = sub.try_recv().unwrap();
    assert!(pkt.is_keyframe);
    assert_eq!(pkt.codec, CodecKind::H265);
    assert_eq!(pkt.codec_config.as_deref(), Some(hevc_cfg.as_slice()));

    let mut dec = MockDecoder::new();
    assert_eq!(dec.backend_kind(), DecoderBackendKind::Mock);
    dec.configure(&DecoderConfig {
        codec: CodecKind::H265,
        extradata: hevc_cfg,
        output_format: PixelFormat::Nv12,
        target_width: Some(320),
        target_height: Some(180),
    })
    .unwrap();

    let frames = dec.push_packet(&pkt).unwrap();
    assert_eq!(frames.len(), 1);
    assert_eq!(frames[0].pts, 90_000);
    assert_eq!(frames[0].dts, 87_000);
    assert_eq!(frames[0].stride, 320);
    assert_eq!(frames[0].stream_epoch, 1);
}
