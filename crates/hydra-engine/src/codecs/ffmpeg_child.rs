//! Managed FFmpeg child process with dedicated stdin writer & stdout reader threads
//! (bounded channels), 64 KB stderr ring buffer drain, and PR_SET_PDEATHSIG(SIGTERM) on Linux.

use std::io::{Read, Write};
use std::process::{Child, Command, Stdio};
use std::thread::{self, JoinHandle};

use crossbeam_channel::{bounded, Receiver, Sender};

use crate::codecs::ffmpeg_stderr::{StderrRing, MAX_STDERR_BYTES};
use crate::codecs::{CodecError, DecoderBackendKind};
use crate::media::types::{CodecKind, PixelFormat};

const STDIN_CHANNEL_CAP: usize = 32;
const STDOUT_CHANNEL_CAP: usize = 16;

pub(crate) struct RunningChild {
    pub(crate) child: Child,
    pub(crate) stdin_tx: Option<Sender<Vec<u8>>>,
    stdin_thread: Option<JoinHandle<()>>,
    pub(crate) stdout_rx: Receiver<Vec<u8>>,
    stdout_thread: Option<JoinHandle<()>>,
    pub(crate) stderr_ring: StderrRing,
    stderr_thread: Option<JoinHandle<()>>,
}

impl RunningChild {
    pub(crate) fn spawn(
        ffmpeg_bin: &str,
        codec: CodecKind,
        output_format: PixelFormat,
        backend_kind: DecoderBackendKind,
        decoder_name: &str,
        frame_bytes: usize,
    ) -> Result<Self, CodecError> {
        let in_fmt = match codec {
            CodecKind::H264 => "h264",
            CodecKind::H265 => "hevc",
            other => return Err(CodecError::UnsupportedCodec(other)),
        };
        let pix_fmt = match output_format {
            PixelFormat::Nv12 => "nv12",
            PixelFormat::Rgb24 => "rgb24",
            PixelFormat::Bgr24 => "bgr24",
        };

        let mut cmd = Command::new(ffmpeg_bin);
        cmd.args(["-hide_banner", "-loglevel", "warning"]);
        if backend_kind == DecoderBackendKind::FfmpegCuvid {
            cmd.args(["-c:v", decoder_name]);
        }
        cmd.args([
            "-f", in_fmt,
            "-i", "pipe:0",
            "-an", "-sn", "-dn",
            "-fps_mode", "passthrough",
            "-copyts",
            "-pix_fmt", pix_fmt,
            "-f", "rawvideo",
            "pipe:1",
        ]);
        cmd.stdin(Stdio::piped()).stdout(Stdio::piped()).stderr(Stdio::piped());

        #[cfg(target_os = "linux")]
        {
            use std::os::unix::process::CommandExt;
            unsafe {
                cmd.pre_exec(|| {
                    libc::prctl(libc::PR_SET_PDEATHSIG, libc::SIGTERM);
                    Ok(())
                });
            }
        }

        #[cfg(windows)]
        {
            use std::os::windows::process::CommandExt;
            const CREATE_NO_WINDOW: u32 = 0x08000000;
            cmd.creation_flags(CREATE_NO_WINDOW);
        }

        let mut child = cmd
            .spawn()
            .map_err(|e| CodecError::BackendError(format!("spawn ffmpeg failed: {}", e)))?;
        let mut stdin = child
            .stdin
            .take()
            .ok_or_else(|| CodecError::BackendError("missing ffmpeg stdin pipe".into()))?;
        let mut stdout = child
            .stdout
            .take()
            .ok_or_else(|| CodecError::BackendError("missing ffmpeg stdout pipe".into()))?;
        let stderr = child
            .stderr
            .take()
            .ok_or_else(|| CodecError::BackendError("missing ffmpeg stderr pipe".into()))?;

        let (stderr_ring, stderr_thread) = StderrRing::spawn_drain(stderr, MAX_STDERR_BYTES);
        let (stdin_tx, stdin_rx) = bounded::<Vec<u8>>(STDIN_CHANNEL_CAP);
        let stdin_thread = thread::spawn(move || {
            for buf in stdin_rx {
                if stdin.write_all(&buf).is_err() {
                    break;
                }
                let _ = stdin.flush();
            }
        });
        let (tx, rx) = bounded::<Vec<u8>>(STDOUT_CHANNEL_CAP);
        // INVARIANT: Never replace tx.send with silent try_send drop here.
        // FFmpeg rawvideo stdout carries no frame headers/timestamps; matching relies on
        // strict positional lockstep with `TimestampTracker`. Dropping a single frame
        // here would permanently shift PTS/DTS for all subsequent frames until epoch reset.
        let stdout_thread = thread::spawn(move || {
            loop {
                let mut frame = vec![0u8; frame_bytes];
                match stdout.read_exact(&mut frame) {
                    Ok(()) => {
                        if tx.send(frame).is_err() {
                            break;
                        }
                    }
                    Err(_) => break,
                }
            }
        });

        Ok(Self {
            child,
            stdin_tx: Some(stdin_tx),
            stdin_thread: Some(stdin_thread),
            stdout_rx: rx,
            stdout_thread: Some(stdout_thread),
            stderr_ring,
            stderr_thread: Some(stderr_thread),
        })
    }

    pub(crate) fn shutdown(&mut self) {
        // Drop both channel endpoints before joining threads so blocked
        // stdin_rx recv or stdout_thread tx.send unblock immediately.
        drop(self.stdin_tx.take());
        drop(std::mem::replace(&mut self.stdout_rx, crossbeam_channel::never()));
        let _ = self.child.kill();
        let _ = self.child.wait();
        if let Some(h) = self.stdin_thread.take() {
            let _ = h.join();
        }
        if let Some(h) = self.stdout_thread.take() {
            let _ = h.join();
        }
        if let Some(h) = self.stderr_thread.take() {
            let _ = h.join();
        }
    }
}
