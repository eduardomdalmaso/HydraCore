import { apiFetch, withAuthQuery } from './api.js';

let currentStream = '';

export async function openPlaybackDrawer(streamId) {
  currentStream = streamId;
  const drawer = document.getElementById('playback-drawer');
  const label = document.getElementById('pb-stream-label');
  const sel = document.getElementById('pb-frag-select');
  const video = document.getElementById('pb-video');

  label.textContent = streamId;
  drawer.classList.remove('hidden');
  sel.innerHTML = '';

  try {
    const res = await apiFetch(`/api/v1/streams/${encodeURIComponent(streamId)}/recordings/fragments?limit=50`);
    const frags = (res && res.fragments) || (Array.isArray(res) ? res : []);
    if (frags.length === 0) {
      const opt = document.createElement('option');
      opt.textContent = '0 SEGMENTOS';
      sel.appendChild(opt);
      video.removeAttribute('src');
      return;
    }
    frags.forEach((f) => {
      const opt = document.createElement('option');
      opt.value = f.id;
      opt.textContent = `${f.id} (${Number(f.duration_seconds || 0).toFixed(1)}s)`;
      sel.appendChild(opt);
    });
    loadSelectedFragment();
  } catch (err) {
    const opt = document.createElement('option');
    opt.textContent = err.message;
    sel.appendChild(opt);
  }
}

function loadSelectedFragment() {
  const sel = document.getElementById('pb-frag-select');
  const video = document.getElementById('pb-video');
  if (!currentStream || !sel.value) return;
  video.src = withAuthQuery(`/api/v1/streams/${encodeURIComponent(currentStream)}/recordings/fragments/${encodeURIComponent(sel.value)}`);
  video.play().catch(() => {});
}

export function initPlaybackControls() {
  const sel = document.getElementById('pb-frag-select');
  const video = document.getElementById('pb-video');

  sel.onchange = loadSelectedFragment;

  document.querySelectorAll('.pb-speed').forEach((btn) => {
    btn.onclick = () => {
      const rate = Number(btn.dataset.rate) || 1;
      video.playbackRate = rate;
      document.querySelectorAll('.pb-speed').forEach((b) => b.classList.toggle('btn-primary', b === btn));
    };
  });

  document.getElementById('pb-back-10').onclick = () => { video.currentTime = Math.max(0, video.currentTime - 10); };
  document.getElementById('pb-fwd-10').onclick = () => { video.currentTime = video.currentTime + 10; };

  document.getElementById('pb-export-btn').onclick = () => {
    if (!currentStream) return;
    window.open(withAuthQuery(`/api/v1/streams/${encodeURIComponent(currentStream)}/recordings/export`), '_blank');
  };

  document.getElementById('pb-close-btn').onclick = () => {
    video.pause();
    video.removeAttribute('src');
    document.getElementById('playback-drawer').classList.add('hidden');
  };
}
