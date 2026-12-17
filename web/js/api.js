export function getToken() {
  const el = document.getElementById('auth-token');
  return (el && el.value.trim()) || localStorage.getItem('hydra_token') || '';
}

export function saveToken(val) {
  localStorage.setItem('hydra_token', (val || '').trim());
}

export async function apiFetch(path, options = {}) {
  const headers = Object.assign({ 'Content-Type': 'application/json' }, options.headers || {});
  const tok = getToken();
  if (tok) {
    headers['Authorization'] = `Bearer ${tok}`;
    headers['X-API-Key'] = tok;
  }
  const res = await fetch(path, Object.assign({}, options, { headers }));
  if (res.status === 204) {
    return null;
  }
  const text = await res.text();
  let data = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch (_) {
    data = { raw: text };
  }
  if (!res.ok) {
    const msg = (data && (data.error || data.detail)) || `HTTP ${res.status}`;
    throw new Error(msg);
  }
  return data;
}

export function buildWSPUrl(streamId, profile = 'sub') {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  const tok = getToken();
  const q = new URLSearchParams({ profile });
  if (tok) q.set('token', tok);
  return `${proto}//${location.host}/api/v1/streams/${encodeURIComponent(streamId)}/wsp?${q.toString()}`;
}

export function withAuthQuery(path) {
  const tok = getToken();
  if (!tok) return path;
  const sep = path.includes('?') ? '&' : '?';
  return `${path}${sep}token=${encodeURIComponent(tok)}`;
}
