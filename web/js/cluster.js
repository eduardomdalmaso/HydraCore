import { apiFetch } from './api.js';

export async function loadClusterPanel() {
  const clBody = document.getElementById('cluster-table-body');
  try {
    const cl = await apiFetch('/api/v1/cluster/metrics');
    clBody.innerHTML = '';
    (cl.nodes || []).forEach((n) => {
      const tr = document.createElement('tr');
      tr.innerHTML = `
        <td class="mono">${n.node_id}</td>
        <td class="mono">${String(n.role || '').toUpperCase()}</td>
        <td class="mono">${n.ip || '127.0.0.1'}</td>
        <td class="mono">${Number(n.cpu_usage_pct || 0).toFixed(1)}</td>
        <td class="mono">${Number(n.net_usage_pct || 0).toFixed(1)}</td>
        <td class="mono">${Number(n.load_score || 0).toFixed(1)}</td>
        <td class="mono">${n.active_streams || 0}</td>
      `;
      clBody.appendChild(tr);
    });
  } catch (_) {}
}

export function initClusterActions() {
  const clOut = document.getElementById('cluster-out');

  document.getElementById('btn-pair-nats').onclick = async () => {
    try {
      const r = await apiFetch('/api/v1/cluster/pair', {
        method: 'POST',
        body: JSON.stringify({ nats_url: document.getElementById('pair-nats-url').value.trim() })
      });
      clOut.textContent = JSON.stringify(r);
      loadClusterPanel();
    } catch (err) { clOut.textContent = err.message; }
  };

  document.getElementById('btn-udp-discover').onclick = async () => {
    try {
      const r = await apiFetch('/api/v1/cluster/discover');
      clOut.textContent = JSON.stringify(r);
    } catch (err) { clOut.textContent = err.message; }
  };
}
