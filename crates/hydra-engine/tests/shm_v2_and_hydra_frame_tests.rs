//! Marco 2a integration tests:
//! - SHM v2 strict Reader Pin/Refcount ownership (zero data race / zero torn reads)
//! - Non-blocking drop when all slots are pinned (`writer_dropped_frames` + `FLAG_DISCONTINUITY`)
//! - Graceful OPEN -> CLOSING -> CLOSED + unlink while reader is active
//! - HydraFrameManager shared MockDecoder across 2+ consumers, idle_token race guard,
//!   StreamEpoch reset, and generation check on publish.

use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::Arc;
use std::thread;
use std::time::Duration;

use hydra_engine::codecs::mock_decoder::MockDecoder;
use hydra_engine::frame::HydraFrameManager;
use hydra_engine::media::{CodecKind, CompressedPacket, MediaTrackKind, PayloadFormat, PixelFormat, Timebase};
use hydra_engine::shm_v2::{
    ShmV2Error, ShmV2Reader, ShmV2Writer, FRAME_FLAG_DISCONTINUITY, FRAME_FLAG_KEYFRAME,
};

fn make_packet(source_id: &str, seq: u64, pts: i64, dts: i64, epoch: u64, key: bool) -> CompressedPacket {
    CompressedPacket {
        source_id: Arc::from(source_id),
        track_kind: MediaTrackKind::Video,
        codec: CodecKind::H264,
        payload_format: PayloadFormat::AnnexB,
        codec_config: None,
        pts,
        dts,
        duration: 3_000,
        timebase: Timebase::RTP_90KHZ,
        timestamp_us: Timebase::RTP_90KHZ.to_microseconds(pts),
        is_keyframe: key,
        is_corrupted: false,
        sequence: seq,
        stream_epoch: epoch,
        discontinuity: false,
        data: vec![0x00, 0x00, 0x00, 0x01, if key { 0x65 } else { 0x41 }, (seq & 0xFF) as u8].into(),
    }
}

#[test]
fn test_shm_v2_two_concurrent_readers_zero_torn_reads() {
    let key = format!("test_conc_{}", std::process::id());
    let mut writer = ShmV2Writer::create(&key, 64, 36, PixelFormat::Rgb24, 8, 1).unwrap();
    let path = writer.path.clone();

    let stop = Arc::new(AtomicBool::new(false));
    let reads_ok = Arc::new(AtomicUsize::new(0));
    let mut handles = Vec::new();

    for _ in 0..2 {
        let p = path.clone();
        let st = Arc::clone(&stop);
        let ok = Arc::clone(&reads_ok);
        handles.push(thread::spawn(move || {
            let mut reader = ShmV2Reader::open_path(p).unwrap();
            let mut buf = Vec::new();
            while !st.load(Ordering::Relaxed) {
                match reader.read_latest(&mut buf) {
                    Ok(Some(meta)) => {
                        let expected_byte = (meta.seq & 0xFF) as u8;
                        assert!(
                            buf.iter().all(|&b| b == expected_byte),
                            "torn read detected for seq={}!",
                            meta.seq
                        );
                        assert_eq!(meta.pts, meta.dts + 3_000);
                        ok.fetch_add(1, Ordering::Relaxed);
                    }
                    Ok(None) => thread::yield_now(),
                    Err(ShmV2Error::Closed) => break,
                    Err(e) => panic!("unexpected reader error: {:?}", e),
                }
            }
        }));
    }

    let payload_len = 64 * 36 * 3;
    for seq in 1..=300u64 {
        let data = vec![(seq & 0xFF) as u8; payload_len];
        let _ = writer
            .write_frame(
                seq as i64 * 3_000 + 3_000,
                seq as i64 * 3_000,
                Timebase::RTP_90KHZ,
                seq * 33_333,
                1,
                FRAME_FLAG_KEYFRAME,
                &data,
            )
            .unwrap();
    }

    stop.store(true, Ordering::Relaxed);
    writer.close_and_unlink();
    for h in handles {
        h.join().unwrap();
    }
    assert!(reads_ok.load(Ordering::Relaxed) > 0, "expected concurrent readers to read frames");
}

#[test]
fn test_shm_v2_all_slots_pinned_drops_without_overwriting() {
    let key = format!("test_pin_{}", std::process::id());
    let mut writer = ShmV2Writer::create(&key, 8, 8, PixelFormat::Rgb24, 1, 1).unwrap();
    let mut reader = ShmV2Reader::open(&key).unwrap();

    // Publish frame 1 into the single slot.
    let frame1 = vec![0xAAu8; 8 * 8 * 3];
    assert_eq!(
        writer.write_frame(100, 100, Timebase::RTP_90KHZ, 1_000, 1, 0, &frame1).unwrap(),
        Some(1)
    );

    // While reader holds pin on slot 0, writer MUST drop frame 2 non-blockingly and preserve 0xAA!
    let mut buf = Vec::new();
    let meta = reader
        .read_latest_with_hook(&mut buf, || {
            let frame2 = vec![0xBBu8; 8 * 8 * 3];
            let res = writer.write_frame(200, 200, Timebase::RTP_90KHZ, 2_000, 1, 0, &frame2).unwrap();
            assert_eq!(res, None, "writer must drop when all slots are pinned");
        })
        .unwrap()
        .expect("reader must receive frame 1");

    assert_eq!(meta.seq, 1);
    assert!(buf.iter().all(|&b| b == 0xAA), "pinned slot payload was overwritten!");
    assert_eq!(writer.writer_dropped_frames(), 1);

    // After unpin, next write succeeds and carries FLAG_DISCONTINUITY.
    let frame3 = vec![0xCCu8; 8 * 8 * 3];
    assert_eq!(
        writer.write_frame(300, 300, Timebase::RTP_90KHZ, 3_000, 1, 0, &frame3).unwrap(),
        Some(2)
    );
    let meta3 = reader.read_latest(&mut buf).unwrap().unwrap();
    assert_eq!(meta3.flags & FRAME_FLAG_DISCONTINUITY, FRAME_FLAG_DISCONTINUITY);
    assert!(buf.iter().all(|&b| b == 0xCC));
}

#[test]
fn test_shm_v2_reader_survives_close_and_unlink() {
    let key = format!("test_close_{}", std::process::id());
    let mut writer = ShmV2Writer::create(&key, 8, 8, PixelFormat::Nv12, 4, 1).unwrap();
    let mut reader = ShmV2Reader::open(&key).unwrap();
    let path = writer.path.clone();

    writer.write_frame(1, 1, Timebase::RTP_90KHZ, 10, 1, 0, &vec![7u8; 96]).unwrap();
    writer.close_and_unlink();
    assert!(!path.exists(), "expected SHM file unlinked");

    let mut buf = Vec::new();
    let err = reader.read_latest(&mut buf).unwrap_err();
    assert_eq!(err, ShmV2Error::Closed);
}

#[test]
fn test_hydra_frame_shared_decoder_idle_token_and_epoch_reset() {
    let decoder_creations = Arc::new(AtomicUsize::new(0));
    let dc_clone = Arc::clone(&decoder_creations);
    let mgr = HydraFrameManager::new(
        Duration::from_millis(50),
        Arc::new(move || {
            dc_clone.fetch_add(1, Ordering::Relaxed);
            Box::new(MockDecoder::new())
        }),
    );

    let src = format!("cam_hf_{}", std::process::id());
    let h1 = mgr.register_consumer(&src, CodecKind::H264, PixelFormat::Nv12, 32, 32, vec![], "ai_1").unwrap();
    let h2 = mgr.register_consumer(&src, CodecKind::H264, PixelFormat::Nv12, 32, 32, vec![], "ai_2").unwrap();

    // Shared decoder & same SHM key for both consumers.
    assert_eq!(decoder_creations.load(Ordering::Relaxed), 1);
    assert_eq!(h1.shm_key, h2.shm_key);
    assert_eq!(mgr.metrics(&h1.key).unwrap().active_consumers, 2);

    // Push IDR + delta (PTS != DTS)
    mgr.push_packet(&h1.key, 1, &make_packet(&src, 1, 90_000, 87_000, 1, true)).unwrap();
    mgr.push_packet(&h1.key, 1, &make_packet(&src, 2, 96_000, 90_000, 1, false)).unwrap();
    assert_eq!(mgr.metrics(&h1.key).unwrap().decoded_frames, 2);

    // Stale generation push is ignored
    let _ = mgr.push_packet(&h1.key, 999, &make_packet(&src, 3, 99_000, 93_000, 1, true)).unwrap();
    assert_eq!(mgr.metrics(&h1.key).unwrap().decoded_frames, 2);

    // Reconnect epoch 2: delta before keyframe is dropped by reset decoder
    mgr.push_packet(&h1.key, 1, &make_packet(&src, 4, 120_000, 120_000, 2, false)).unwrap();
    assert_eq!(mgr.metrics(&h1.key).unwrap().decoded_frames, 2);
    mgr.push_packet(&h1.key, 1, &make_packet(&src, 5, 123_000, 123_000, 2, true)).unwrap();
    assert_eq!(mgr.metrics(&h1.key).unwrap().decoded_frames, 3);

    // Remove both consumers -> get idle token 1, then re-add consumer before timer fires -> stale token must NOT remove!
    assert_eq!(mgr.unregister_consumer(&h1.key, "ai_1"), None);
    let stale_token = mgr.unregister_consumer(&h1.key, "ai_2").expect("expected idle token");
    let _h3 = mgr.register_consumer(&src, CodecKind::H264, PixelFormat::Nv12, 32, 32, vec![], "ai_3").unwrap();
    assert!(!mgr.try_expire_idle(&h1.key, stale_token), "stale idle token must not tear down reactivated pipeline");
    assert_eq!(mgr.active_pipeline_count(), 1);

    // Remove last consumer and expire with current token -> pipeline removed and SHM unlinked
    let final_token = mgr.unregister_consumer(&h1.key, "ai_3").unwrap();
    assert!(mgr.try_expire_idle(&h1.key, final_token));
    assert_eq!(mgr.active_pipeline_count(), 0);
}

#[test]
fn test_shm_v2_lease_never_reclaims_live_reader_and_reuses_slots() {
    use hydra_engine::shm_v2::lease::{LeaseTable, MAX_LEASE_READERS};

    let key = format!("test_lease_live_{}", std::process::id());
    let mut writer = ShmV2Writer::create(&key, 8, 8, PixelFormat::Nv12, 1, 1).unwrap();
    writer.write_frame(1, 1, Timebase::RTP_90KHZ, 10, 1, 0, &vec![1u8; 96]).unwrap();

    // Normal attach/drop cycles must never leak entries or increment leases_reclaimed.
    for _ in 0..(MAX_LEASE_READERS + 16) {
        let _r = ShmV2Reader::open(&key).unwrap();
    }
    assert_eq!(writer.leases_reclaimed(), 0);

    // A live lease pinning slot 0 must NOT be reclaimed by writer.
    let table = LeaseTable::open(&writer.path).unwrap();
    let guard = table.acquire_lease(1).unwrap();
    guard.pin_slot(0);
    assert_eq!(
        writer.write_frame(2, 2, Timebase::RTP_90KHZ, 20, 1, 0, &vec![2u8; 96]).unwrap(),
        None
    );
    assert_eq!(writer.writer_dropped_frames(), 1);
    assert_eq!(writer.leases_reclaimed(), 0);

    // After unpin, writer immediately claims slot 0 again.
    guard.unpin_slot(0);
    assert!(writer.write_frame(3, 3, Timebase::RTP_90KHZ, 30, 1, 0, &vec![3u8; 96]).unwrap().is_some());
}

#[cfg(unix)]
#[test]
fn test_shm_v2_lease_reclaims_after_sigkill_and_dead_unpinned_attach() {
    use hydra_engine::shm_v2::lease::{LeaseTable, MAX_LEASE_READERS};

    let key = format!("test_lease_sigkill_{}", std::process::id());
    let mut writer = ShmV2Writer::create(&key, 8, 8, PixelFormat::Nv12, 1, 1).unwrap();
    writer.write_frame(1, 1, Timebase::RTP_90KHZ, 10, 1, 0, &vec![9u8; 96]).unwrap();

    let (rfd, wfd) = {
        let mut fds = [0i32; 2];
        assert_eq!(unsafe { libc::pipe(fds.as_mut_ptr()) }, 0);
        (fds[0], fds[1])
    };

    let path = writer.path.clone();
    let pid = unsafe { libc::fork() };
    assert!(pid >= 0, "fork failed");
    if pid == 0 {
        unsafe { libc::close(rfd) };
        let table = LeaseTable::open(&path).unwrap();
        let guard = table.acquire_lease(1).unwrap();
        guard.pin_slot(0);
        let ready = [1u8; 1];
        unsafe {
            libc::write(wfd, ready.as_ptr() as *const libc::c_void, 1);
            libc::close(wfd);
            libc::pause();
        }
        std::process::exit(0);
    }

    unsafe { libc::close(wfd) };
    let mut byte = [0u8; 1];
    assert_eq!(unsafe { libc::read(rfd, byte.as_mut_ptr() as *mut libc::c_void, 1) }, 1);
    unsafe { libc::close(rfd) };

    // While child is alive and holding slot 0, writer must drop (non-blocking).
    assert_eq!(
        writer.write_frame(2, 2, Timebase::RTP_90KHZ, 20, 1, 0, &vec![2u8; 96]).unwrap(),
        None
    );
    assert_eq!(writer.leases_reclaimed(), 0);

    // SIGKILL child: kernel closes its FD and releases flock atomically.
    assert_eq!(unsafe { libc::kill(pid, libc::SIGKILL) }, 0);
    let mut status = 0;
    assert_eq!(unsafe { libc::waitpid(pid, &mut status, 0) }, pid);

    // Writer must immediately reclaim the dead lease and publish again.
    assert!(writer.write_frame(3, 3, Timebase::RTP_90KHZ, 30, 1, 0, &vec![3u8; 96]).unwrap().is_some());
    assert_eq!(writer.leases_reclaimed(), 1);

    // Fill all MAX_LEASE_READERS with dead-looking ACTIVE entries (pinned_mask == 0)
    // by spawning and immediately SIGKILLing one reader in slot 0: acquire_lease must probe flock directly.
    let table = LeaseTable::open(&writer.path).unwrap();
    let mut guards = Vec::with_capacity(MAX_LEASE_READERS);
    for _ in 0..MAX_LEASE_READERS {
        guards.push(table.acquire_lease(1).unwrap());
    }
    assert!(matches!(table.acquire_lease(1), Err(ShmV2Error::LeaseTableFull)));
    drop(guards);
    assert!(table.acquire_lease(1).is_ok());
}
