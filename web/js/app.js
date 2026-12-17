import { apiFetch, getToken, saveToken } from './api.js';
import { getLang, setLang, t } from './locales/dict.js';
import { destroyMosaicPlayers, refreshMosaic, setMosaicColumns } from './mosaic.js';
import { initPlaybackControls } from './playback.js';
import { initCameraActions, loadCamerasTable } from './cameras.js';
import { initStorageActions, loadStoragePanel } from './storage.js';
import { initClusterActions, loadClusterPanel } from './cluster.js';

function applyTranslations() {
  document.querySelectorAll('[data-i18n]').forEach((el) => {
    el.textContent = t(el.dataset.i18n);
  });
}

function switchTab(tab) {
  document.querySelectorAll('.tab-btn').forEach((b) => {
    b.classList.toggle('active', b.dataset.tab === tab);
  });
  ['mosaic', 'cameras', 'storage', 'cluster'].forEach((id) => {
    document.getElementById(`view-${id}`).classList.toggle('hidden', id !== tab);
  });
  if (tab === 'mosaic') {
    refreshMosaic();
  } else {
    destroyMosaicPlayers();
    if (tab === 'cameras') loadCamerasTable();
    if (tab === 'storage') loadStoragePanel();
    if (tab === 'cluster') loadClusterPanel();
  }
}

async function pollHeaderTelemetry() {
  const lbl = document.getElementById('hdr-node-stats');
  try {
    const cl = await apiFetch('/api/v1/cluster/metrics');
    const node = (cl.nodes && cl.nodes[0]) || {};
    lbl.textContent = `ROLE: ${String(cl.cluster_role || 'MASTER').toUpperCase()} | SCORE: ${Number(node.load_score || 0).toFixed(1)} | STREAMS: ${cl.total_streams || 0}`;
  } catch (_) {
    lbl.textContent = 'OFFLINE / AUTH REQUIRED';
  }
}

function boot() {
  const langSel = document.getElementById('lang-select');
  langSel.value = getLang();
  langSel.onchange = () => { setLang(langSel.value); applyTranslations(); refreshMosaic(); };

  const tokInput = document.getElementById('auth-token');
  tokInput.value = getToken();
  tokInput.onchange = () => { saveToken(tokInput.value); pollHeaderTelemetry(); refreshMosaic(); };

  document.querySelectorAll('.tab-btn').forEach((btn) => {
    btn.onclick = () => switchTab(btn.dataset.tab);
  });
  document.querySelectorAll('.grid-sel').forEach((btn) => {
    btn.onclick = () => setMosaicColumns(Number(btn.dataset.cols) || 2);
  });
  document.getElementById('btn-refresh-mosaic').onclick = () => refreshMosaic();

  initPlaybackControls();
  initCameraActions(() => pollHeaderTelemetry());
  initStorageActions();
  initClusterActions();

  applyTranslations();
  pollHeaderTelemetry();
  refreshMosaic();
  setInterval(pollHeaderTelemetry, 5000);
}

window.addEventListener('DOMContentLoaded', boot);
