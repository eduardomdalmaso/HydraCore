import { buildWSPUrl } from './api.js';
import { t } from './locales/dict.js';

function detectH264CodecFromAnnexB(bytes) {
  for (let i = 0; i + 7 < bytes.length; i++) {
    if (bytes[i] === 0 && bytes[i + 1] === 0 && bytes[i + 2] === 0 && bytes[i + 3] === 1 && (bytes[i + 4] & 0x1f) === 7) {
      const hex = (b) => b.toString(16).padStart(2, '0');
      return `avc1.${hex(bytes[i + 5])}${hex(bytes[i + 6])}${hex(bytes[i + 7])}`;
    }
  }
  return 'avc1.42e01f';
}

async function resolveSupportedHEVC() {
  for (const codec of ['hev1.1.6.L93.B0', 'hvc1.1.6.L93.B0', 'hev1.1.6.L120.90']) {
    try {
      const res = await VideoDecoder.isConfigSupported({ codec, optimizeForLatency: true });
      if (res && res.supported) return codec;
    } catch (_) {}
  }
  return null;
}

export class WSPCanvasPlayer {
  constructor(stream, profile, canvas, onStatus) {
    this.stream = stream;
    this.profile = profile;
    this.canvas = canvas;
    this.ctx = canvas.getContext('2d');
    this.onStatus = onStatus;
    this.ws = null;
    this.decoder = null;
    this.configured = false;
    this.paused = false;
    const c = String(stream.codec || '').toLowerCase();
    this.isHEVC = c.includes('265') || c.includes('hevc');
  }

  async start() {
    if (!('VideoDecoder' in window)) {
      this.onStatus(this.isHEVC ? t('unsupported_h265') : t('unsupported_webcodecs'), true);
      return;
    }
    if (this.isHEVC) {
      this.hevcCodec = await resolveSupportedHEVC();
      if (!this.hevcCodec) { this.onStatus(t('unsupported_h265'), true); return; }
    }
    this.onStatus(t('waiting_frames'), false);
    this.ws = new WebSocket(buildWSPUrl(this.stream.stream_id, this.profile));
    this.ws.binaryType = 'arraybuffer';
    this.ws.onmessage = (ev) => this.handleMessage(ev);
  }

  async handleMessage(ev) {
    if (this.paused) return;
    if (typeof ev.data === 'string') {
      try {
        const c = String(JSON.parse(ev.data).codec || '').toLowerCase();
        if ((c.includes('265') || c.includes('hevc')) && !this.isHEVC) {
          this.isHEVC = true;
          this.hevcCodec = await resolveSupportedHEVC();
          if (!this.hevcCodec) { this.onStatus(t('unsupported_h265'), true); this.stop(); }
        }
      } catch (_) {}
      return;
    }
    const buf = new Uint8Array(ev.data);
    if (buf.length <= 9) return;
    const isKey = buf[0] === 0x01;
    const tsUs = Number(new DataView(ev.data).getBigUint64(1, false));
    const annexB = buf.subarray(9);

    if (!this.configured) {
      if (!isKey) return;
      this.initDecoder(this.isHEVC ? this.hevcCodec : detectH264CodecFromAnnexB(annexB));
    }
    if (this.decoder && this.decoder.state === 'configured') {
      try {
        this.decoder.decode(new EncodedVideoChunk({ type: isKey ? 'key' : 'delta', timestamp: tsUs, data: annexB }));
      } catch (_) {}
    }
  }

  initDecoder(codec) {
    this.decoder = new VideoDecoder({
      output: (frame) => {
        if (this.canvas.width !== frame.displayWidth || this.canvas.height !== frame.displayHeight) {
          this.canvas.width = frame.displayWidth || 1280;
          this.canvas.height = frame.displayHeight || 720;
        }
        this.ctx.drawImage(frame, 0, 0, this.canvas.width, this.canvas.height);
        frame.close();
        this.onStatus('', false);
      },
      error: () => this.onStatus(this.isHEVC ? t('unsupported_h265') : t('unsupported_webcodecs'), true)
    });
    this.decoder.configure({ codec, optimizeForLatency: true });
    this.configured = true;
  }

  stop() {
    if (this.ws) { try { this.ws.close(); } catch (_) {} this.ws = null; }
    if (this.decoder && this.decoder.state !== 'closed') { try { this.decoder.close(); } catch (_) {} }
    this.decoder = null;
    this.configured = false;
  }
}
