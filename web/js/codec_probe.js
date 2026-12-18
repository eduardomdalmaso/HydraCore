const JITTER_BUFFER_MS = 140;
const MAX_QUEUE_FRAMES = 36;

export function detectH264Codec(bytes) {
  for (let i = 0; i + 7 < bytes.length; i++) {
    if (bytes[i] === 0 && bytes[i + 1] === 0 && bytes[i + 2] === 0 && bytes[i + 3] === 1 && (bytes[i + 4] & 0x1f) === 7) {
      const h = (b) => b.toString(16).padStart(2, '0');
      return `avc1.${h(bytes[i + 5])}${h(bytes[i + 6])}${h(bytes[i + 7])}`;
    }
  }
  return 'avc1.42e01f';
}

export async function resolveHEVC() {
  for (const codec of ['hev1.1.6.L93.B0', 'hvc1.1.6.L93.B0', 'hev1.1.6.L120.90']) {
    try {
      const r = await VideoDecoder.isConfigSupported({ codec, optimizeForLatency: true });
      if (r && r.supported) return codec;
    } catch (_) {}
  }
  return null;
}

export class FramePlayoutBuffer {
  constructor() {
    this.queue = [];
    this.anchor = null;
    this.bootMs = 0;
  }

  push(frame) {
    const now = performance.now();
    if (!this.bootMs) this.bootMs = now;
    if (document.hidden || (now - this.bootMs < 80 && this.queue.length >= 1)) {
      while (this.queue.length) this.queue.shift().close();
      this.queue.push(frame);
      this.anchor = null;
      return;
    }
    if (this.queue.length >= MAX_QUEUE_FRAMES) {
      while (this.queue.length > 2) this.queue.shift().close();
      this.anchor = null;
    }
    this.queue.push(frame);
  }

  popDue(nowMs) {
    if (!this.queue.length) return null;
    const headMs = (this.queue[0].timestamp || 0) / 1000;
    if (!this.anchor || Math.abs((this.anchor.wall + (headMs - this.anchor.media)) - nowMs) > 650) {
      this.anchor = { media: headMs, wall: nowMs + JITTER_BUFFER_MS };
    }
    let chosen = null;
    while (this.queue.length && (this.anchor.wall + ((this.queue[0].timestamp || 0) / 1000 - this.anchor.media)) <= nowMs) {
      if (chosen) chosen.close();
      chosen = this.queue.shift();
    }
    return chosen;
  }

  clear() {
    while (this.queue.length) this.queue.shift().close();
    this.anchor = null;
    this.bootMs = 0;
  }
}
