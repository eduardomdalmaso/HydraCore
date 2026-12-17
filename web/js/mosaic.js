import { apiFetch } from './api.js';
import { WSPCanvasPlayer } from './wsp_decoder.js';
import { openPlaybackDrawer } from './playback.js';
import { t } from './locales/dict.js';

let currentCols = 2;
let focusedStreamId = null;
let activePlayers = [];
let observer = null;

export function setMosaicColumns(cols) {
  currentCols = cols;
  focusedStreamId = null;
  document.querySelectorAll('.grid-sel').forEach((b) => {
    b.classList.toggle('btn-primary', Number(b.dataset.cols) === cols);
  });
  refreshMosaic();
}

export function destroyMosaicPlayers() {
  if (observer) { observer.disconnect(); observer = null; }
  activePlayers.forEach((p) => p.stop());
  activePlayers = [];
}

export async function refreshMosaic() {
  destroyMosaicPlayers();
  const grid = document.getElementById('mosaic-grid');
  const cols = focusedStreamId ? 1 : currentCols;
  grid.className = `mosaic-grid grid-${cols}`;
  grid.innerHTML = '';

  let streams = [];
  try {
    const res = await apiFetch('/api/v1/streams?limit=32');
    streams = (res && res.streams) || [];
  } catch (err) {
    grid.innerHTML = `<div class="card mono">${err.message}</div>`;
    return;
  }

  if (focusedStreamId) {
    streams = streams.filter((s) => s.stream_id === focusedStreamId);
  } else {
    streams = streams.slice(0, cols * cols);
  }

  if (streams.length === 0) {
    grid.innerHTML = `<div class="card mono muted">${t('no_streams')}</div>`;
    return;
  }

  observer = new IntersectionObserver((entries) => {
    entries.forEach((entry) => {
      const player = entry.target.__wspPlayer;
      if (player) player.paused = !entry.isIntersecting;
    });
  }, { threshold: 0.05 });

  const profile = cols === 1 ? 'main' : 'sub';

  streams.forEach((st) => {
    const tile = document.createElement('div');
    tile.className = 'cam-tile';
    const canvas = document.createElement('canvas');
    const warn = document.createElement('div');
    warn.className = 'tile-warn hidden';

    const hud = document.createElement('div');
    hud.className = 'tile-hud';
    hud.innerHTML = `
      <span>${st.stream_id} // ${(st.codec || 'H264').toUpperCase()} // ${profile.toUpperCase()}</span>
      <div class="tile-actions">
        <button class="btn btn-pb" style="padding:2px 6px;font-size:10px">${t('open_playback')}</button>
        <button class="btn btn-max" style="padding:2px 6px;font-size:10px">${t('maximize')}</button>
      </div>
    `;

    hud.querySelector('.btn-pb').onclick = () => openPlaybackDrawer(st.stream_id);
    hud.querySelector('.btn-max').onclick = () => {
      focusedStreamId = focusedStreamId === st.stream_id ? null : st.stream_id;
      refreshMosaic();
    };

    tile.append(canvas, hud, warn);
    grid.appendChild(tile);

    const player = new WSPCanvasPlayer(st, profile, canvas, (msg, isError) => {
      if (!msg) {
        warn.classList.add('hidden');
      } else {
        warn.textContent = msg;
        warn.style.borderTop = isError ? '1px solid var(--c-fg)' : 'none';
        warn.classList.remove('hidden');
      }
    });
    tile.__wspPlayer = player;
    observer.observe(tile);
    activePlayers.push(player);
    player.start();
  });
}
