import { buildWSPUrl } from './api.js';
import { detectH264Codec, FramePlayoutBuffer, resolveHEVC } from './codec_probe.js';
import { t } from './locales/dict.js';

export class WSPCanvasPlayer {
  constructor(stream, profile, canvas, onStatus) {
    this.stream = stream;
    this.profile = profile;
    this.canvas = canvas;
    this.ctx = canvas.getContext('2d', { alpha: false, desynchronized: true }) || canvas.getContext('2d');
    this.onStatus = onStatus;
    this.ws = null;
    this.decoder = null;
    this.configured = false;
    this.needKey = true;
    this.paused = false;
    this.playout = new FramePlayoutBuffer();
    this.rafId = 0;
    this.bgTimer = 0;
    this.lastRafMs = 0;
    this.isHEVC = /265|hevc/i.test(String(stream.codec || ''));
  }

  async start() {
    if (!('VideoDecoder' in window)) {
      this.onStatus(this.isHEVC ? t('unsupported_h265') : t('unsupported_webcodecs'), true);
      return;
    }
    if (this.isHEVC && !(this.hevcCodec = await resolveHEVC())) {
      this.onStatus(t('unsupported_h265'), true);
      return;
    }
    this.onStatus(t('waiting_frames'), false);
    this.ws = new WebSocket(buildWSPUrl(this.stream.stream_id, this.profile));
    this.ws.binaryType = 'arraybuffer';
    this.ws.onmessage = (ev) => this.handleMessage(ev);
    const tick = (now) => { this.lastRafMs = now; this.renderDue(now); if (this.ws) this.rafId = requestAnimationFrame(tick); };
    this.rafId = requestAnimationFrame(tick);
    this.bgTimer = setInterval(() => {
      const now = performance.now();
      if (this.ws && !document.hidden && now - this.lastRafMs > 180) this.renderDue(now);
    }, 45);
  }

  async handleMessage(ev) {
    if (typeof ev.data === 'string') {
      try {
        if (/265|hevc/i.test(String(JSON.parse(ev.data).codec || '')) && !this.isHEVC) {
          this.isHEVC = true;
          this.configured = false;
          this.needKey = true;
          if (!(this.hevcCodec = await resolveHEVC())) { this.onStatus(t('unsupported_h265'), true); this.stop(); }
        }
      } catch (_) {}
      return;
    }
    if (this.paused) { this.needKey = true; return; }
    const buf = new Uint8Array(ev.data);
    if (buf.length <= 9) return;
    const isKey = buf[0] === 0x01;
    const tsUs = Number(new DataView(ev.data).getBigUint64(1, false));
    const annexB = buf.subarray(9);

    if (!this.configured) {
      if (!isKey) return;
      this.initDecoder(this.isHEVC ? this.hevcCodec : detectH264Codec(annexB));
    }
    if (this.needKey && !isKey) return;
    if (this.decoder && this.decoder.state === 'configured') {
      if (this.decoder.decodeQueueSize > 90) { this.needKey = true; return; }
      try {
        this.decoder.decode(new EncodedVideoChunk({ type: isKey ? 'key' : 'delta', timestamp: tsUs, data: annexB }));
        this.needKey = false;
      } catch (_) { this.needKey = true; }
    }
  }

  initDecoder(codec) {
    if (this.decoder && this.decoder.state !== 'closed') { try { this.decoder.close(); } catch (_) {} }
    this.playout.clear();
    this.decoder = new VideoDecoder({
      output: (frame) => {
        if (this.paused) { frame.close(); return; }
        this.playout.push(frame);
      },
      error: () => this.onStatus(this.isHEVC ? t('unsupported_h265') : t('unsupported_webcodecs'), true)
    });
    this.decoder.configure({ codec, optimizeForLatency: true });
    this.configured = true;
    this.needKey = true;
  }

  renderDue(nowMs) {
    const chosen = this.playout.popDue(nowMs);
    if (!chosen) return;
    if (this.canvas.width !== chosen.displayWidth || this.canvas.height !== chosen.displayHeight) {
      this.canvas.width = chosen.displayWidth || 1280;
      this.canvas.height = chosen.displayHeight || 720;
    }
    this.ctx.drawImage(chosen, 0, 0, this.canvas.width, this.canvas.height);
    chosen.close();
    this.onStatus('', false);
  }

  stop() {
    if (this.rafId) { cancelAnimationFrame(this.rafId); this.rafId = 0; }
    if (this.bgTimer) { clearInterval(this.bgTimer); this.bgTimer = 0; }
    this.playout.clear();
    if (this.ws) { try { this.ws.close(); } catch (_) {} this.ws = null; }
    if (this.decoder && this.decoder.state !== 'closed') { try { this.decoder.close(); } catch (_) {} }
    this.decoder = null;
    this.configured = false;
    this.needKey = true;
  }
}
