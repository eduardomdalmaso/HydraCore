import { apiFetch } from './api.js';
import { t } from './locales/dict.js';

export async function loadStoragePanel() {
  const stOut = document.getElementById('st-status-out');
  const diskBody = document.getElementById('disk-table-body');
  try {
    const res = await apiFetch('/api/v1/storage/config');
    const cfg = res.config || {};
    const st = res.status || {};
    document.getElementById('st-mode').value = cfg.mode || 'jbod_spillover';
    document.getElementById('st-s3-ep').value = cfg.s3_endpoint || '';
    document.getElementById('st-s3-bucket').value = cfg.s3_bucket || '';
    if (st.cleaner) {
      document.getElementById('st-ret-days').value = st.cleaner.retention_days || 30;
      document.getElementById('st-max-pct').value = st.cleaner.max_usage_pct || 90;
    }
    stOut.textContent = `HEALTH: ${st.pool_health || '--'} | QUOTA PAUSE: ${Boolean(st.paused_by_quota)} | HEALED: ${st.healed_parity_shards || 0}`;

    diskBody.innerHTML = '';
    (st.disks || []).forEach((d) => {
      const tr = document.createElement('tr');
      tr.innerHTML = `
        <td class="mono">${d.id}</td>
        <td class="mono">${d.path}</td>
        <td class="mono">${String(d.role || '').toUpperCase()}</td>
        <td class="mono">${Number(d.usage_pct || 0).toFixed(1)}%</td>
        <td class="mono">${String(d.watermark || '').toUpperCase()}</td>
        <td><button class="btn btn-rm" style="padding:2px 6px;font-size:10px">${t('delete')}</button></td>
      `;
      tr.querySelector('.btn-rm').onclick = async () => {
        await apiFetch(`/api/v1/storage/disks/${encodeURIComponent(d.id)}`, { method: 'DELETE' });
        loadStoragePanel();
      };
      diskBody.appendChild(tr);
    });
  } catch (err) {
    stOut.textContent = err.message;
  }
}

export function initStorageActions() {
  const stOut = document.getElementById('st-status-out');

  document.getElementById('btn-save-storage').onclick = async () => {
    try {
      await apiFetch('/api/v1/storage/config', {
        method: 'PUT',
        body: JSON.stringify({
          mode: document.getElementById('st-mode').value,
          s3_endpoint: document.getElementById('st-s3-ep').value.trim(),
          s3_bucket: document.getElementById('st-s3-bucket').value.trim()
        })
      });
      await apiFetch('/api/v1/storage/cleaner', {
        method: 'PUT',
        body: JSON.stringify({
          enabled: true,
          retention_days: Number(document.getElementById('st-ret-days').value) || 30,
          max_usage_pct: Number(document.getElementById('st-max-pct').value) || 90,
          pause_at_pct: 95
        })
      });
      loadStoragePanel();
    } catch (err) { stOut.textContent = err.message; }
  };

  document.getElementById('btn-add-disk').onclick = async () => {
    try {
      await apiFetch('/api/v1/storage/disks', {
        method: 'POST',
        body: JSON.stringify({
          path: document.getElementById('disk-path').value.trim(),
          role: document.getElementById('disk-role').value
        })
      });
      document.getElementById('disk-path').value = '';
      loadStoragePanel();
    } catch (err) { stOut.textContent = err.message; }
  };

  document.getElementById('btn-run-cleaner').onclick = async () => {
    await apiFetch('/api/v1/storage/cleaner/run', { method: 'POST' });
    loadStoragePanel();
  };

  document.getElementById('btn-rebuild-parity').onclick = async () => {
    const r = await apiFetch('/api/v1/storage/rebuild', { method: 'POST' });
    stOut.textContent = JSON.stringify(r);
  };
}
