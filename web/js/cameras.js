import { apiFetch } from './api.js';
import { t } from './locales/dict.js';

function withCreds(rawUrl, user, pass) {
  if (!rawUrl || !user) return rawUrl;
  try {
    const u = new URL(rawUrl);
    u.username = user;
    u.password = pass || '';
    return u.toString();
  } catch (_) {
    return rawUrl;
  }
}

function readForm() {
  const g = (id) => document.getElementById(id).value.trim();
  return {
    proto: g('cam-proto'), id: g('cam-id'), host: g('cam-host'),
    port: Number(g('cam-port')) || 0, user: g('cam-user'), pass: document.getElementById('cam-pass').value,
    url: g('cam-url'), subUrl: g('cam-sub-url'), codec: g('cam-codec'), pinned: g('cam-pinned')
  };
}

export async function loadCamerasTable() {
  const tbody = document.getElementById('cam-table-body');
  tbody.innerHTML = '';
  try {
    const res = await apiFetch('/api/v1/streams?limit=100');
    ((res && res.streams) || []).forEach((st) => {
      const tr = document.createElement('tr');
      const relay = st.retransmit_rtsp_url || `rtsp://${location.hostname}:8554/${st.stream_id}`;
      tr.innerHTML = `<td class="mono">${st.stream_id}</td><td class="mono">${(st.codec || 'h264').toUpperCase()}</td>
        <td class="mono">${Number(st.ingest_fps || 30).toFixed(1)}</td><td class="mono muted">${relay}</td>
        <td><button class="btn btn-del" style="padding:3px 8px;font-size:10px">${t('delete')}</button></td>`;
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
  const scanBox = document.getElementById('onvif-results');

  const runProbe = async () => {
    const f = readForm();
    out.textContent = 'PROBING...';
    try {
      const res = await apiFetch('/api/v1/streams/probe', {
        method: 'POST',
        body: JSON.stringify({
          protocol: f.proto, url: withCreds(f.url, f.user, f.pass),
          ip_address: f.host, port: f.port, username: f.user, password: f.pass
        })
      });
      if (res.rtsp_url) document.getElementById('cam-url').value = withCreds(res.rtsp_url, f.user, f.pass);
      if (res.substream_url) document.getElementById('cam-sub-url').value = withCreds(res.substream_url, f.user, f.pass);
      if (/265|hevc/i.test(String(res.codec || ''))) document.getElementById('cam-codec').value = 'h265';
      else if (/264|avc/i.test(String(res.codec || ''))) document.getElementById('cam-codec').value = 'h264';
      if (!f.id && f.host) document.getElementById('cam-id').value = 'cam_' + f.host.replace(/\W+/g, '_');
      out.textContent = `${res.online ? 'ONLINE' : 'OFFLINE'} // ${res.codec || '--'} // ${res.resolution || '--'} // ${res.error || res.manufacturer || 'OK'}`;
    } catch (err) { out.textContent = err.message; }
  };

  document.getElementById('btn-probe').onclick = runProbe;

  document.getElementById('btn-onvif-scan').onclick = async () => {
    out.textContent = 'ONVIF / LAN RTSP SCAN...';
    scanBox.innerHTML = '';
    try {
      const res = await apiFetch('/api/v1/onvif/discover');
      const devs = (res && res.devices) || [];
      scanBox.classList.toggle('hidden', devs.length === 0);
      devs.forEach((d) => {
        const b = document.createElement('button');
        b.className = 'btn scan-item';
        b.textContent = `${d.ip_address} // ${d.manufacturer || 'ONVIF'} // :${d.port || 80} // ${d.rtsp_url || ''}`;
        b.onclick = () => {
          const f = readForm();
          document.getElementById('cam-host').value = d.ip_address || '';
          document.getElementById('cam-port').value = d.port || 80;
          document.getElementById('cam-proto').value = 'onvif';
          document.getElementById('cam-id').value = 'cam_' + String(d.ip_address || '01').replace(/\W+/g, '_');
          if (d.rtsp_url) {
            const main = withCreds(d.rtsp_url, f.user, f.pass);
            document.getElementById('cam-url').value = main;
            if (main.includes('/stream1')) document.getElementById('cam-sub-url').value = main.replace('/stream1', '/stream2');
          }
          if (f.user) runProbe();
        };
        scanBox.appendChild(b);
      });
      out.textContent = `DISCOVERED: ${devs.length}`;
    } catch (err) { out.textContent = err.message; }
  };

  document.getElementById('btn-save-cam').onclick = async () => {
    const f = readForm();
    const rawMain = f.url || (f.host ? `rtsp://${f.host}:${f.port && f.port !== 2020 && f.port !== 80 ? f.port : 554}/stream1` : '');
    const sourceUrl = withCreds(rawMain, f.user, f.pass);
    const subUrl = withCreds(f.subUrl || (sourceUrl.includes('/stream1') ? sourceUrl.replace('/stream1', '/stream2') : ''), f.user, f.pass);
    const streamId = f.id || (f.host ? 'cam_' + f.host.replace(/\W+/g, '_') : '');
    try {
      await apiFetch('/api/v1/streams', {
        method: 'POST',
        body: JSON.stringify({ stream_id: streamId, source_url: sourceUrl, substream_url: subUrl, codec: f.codec, pinned_node_id: f.pinned, ingest_fps: 30 })
      });
      out.textContent = `OK: ${streamId}`;
      await loadCamerasTable();
      if (onChanged) onChanged();
    } catch (err) { out.textContent = err.message; }
  };
}
