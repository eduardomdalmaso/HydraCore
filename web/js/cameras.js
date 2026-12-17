import { apiFetch } from './api.js';
import { t } from './locales/dict.js';

export async function loadCamerasTable() {
  const tbody = document.getElementById('cam-table-body');
  tbody.innerHTML = '';
  try {
    const res = await apiFetch('/api/v1/streams?limit=100');
    const list = (res && res.streams) || [];
    list.forEach((st) => {
      const tr = document.createElement('tr');
      const relay = st.retransmit_rtsp_url || `rtsp://${location.hostname}:8554/${st.stream_id}`;
      tr.innerHTML = `
        <td class="mono">${st.stream_id}</td>
        <td class="mono">${(st.codec || 'h264').toUpperCase()}</td>
        <td class="mono">${Number(st.ingest_fps || 30).toFixed(1)}</td>
        <td class="mono muted">${relay}</td>
        <td><button class="btn btn-del" style="padding:3px 8px;font-size:10px">${t('delete')}</button></td>
      `;
      tr.querySelector('.btn-del').onclick = async () => {
        await apiFetch(`/api/v1/streams/${encodeURIComponent(st.stream_id)}`, { method: 'DELETE' });
        loadCamerasTable();
      };
      tbody.appendChild(tr);
    });
  } catch (err) {
    tbody.innerHTML = `<tr><td colspan="5" class="mono">${err.message}</td></tr>`;
  }
}

export function initCameraActions(onChanged) {
  const out = document.getElementById('cam-probe-out');

  document.getElementById('btn-probe').onclick = async () => {
    out.textContent = 'PROBING...';
    try {
      const res = await apiFetch('/api/v1/streams/probe', {
        method: 'POST',
        body: JSON.stringify({
          protocol: document.getElementById('cam-proto').value,
          url: document.getElementById('cam-url').value.trim()
        })
      });
      if (res && String(res.codec || '').toLowerCase().includes('265')) {
        document.getElementById('cam-codec').value = 'h265';
      }
      out.textContent = JSON.stringify(res);
    } catch (err) {
      out.textContent = err.message;
    }
  };

  document.getElementById('btn-onvif-scan').onclick = async () => {
    out.textContent = 'ONVIF WS-DISCOVERY...';
    try {
      const res = await apiFetch('/api/v1/onvif/discover');
      out.textContent = JSON.stringify(res);
    } catch (err) {
      out.textContent = err.message;
    }
  };

  document.getElementById('btn-save-cam').onclick = async () => {
    const streamId = document.getElementById('cam-id').value.trim();
    const sourceUrl = document.getElementById('cam-url').value.trim();
    const subUrl = document.getElementById('cam-sub-url').value.trim();
    const codec = document.getElementById('cam-codec').value;
    const pinned = document.getElementById('cam-pinned').value.trim();

    try {
      await apiFetch('/api/v1/streams', {
        method: 'POST',
        body: JSON.stringify({
          stream_id: streamId,
          source_url: sourceUrl,
          substream_url: subUrl,
          codec,
          pinned_node_id: pinned,
          ingest_fps: 30
        })
      });
      out.textContent = `OK: ${streamId}`;
      await loadCamerasTable();
      if (onChanged) onChanged();
    } catch (err) {
      out.textContent = err.message;
    }
  };
}
