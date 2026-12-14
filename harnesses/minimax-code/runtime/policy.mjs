export function isUrlAllowedByPolicy(rawUrl, allowedDomains) {
  let u;
  try {
    u = new URL(String(rawUrl));
  } catch {
    return false;
  }
  const proto = u.protocol.toLowerCase();
  if (proto !== 'http:' && proto !== 'https:') {
    return false;
  }
  if (!Array.isArray(allowedDomains) || allowedDomains.length === 0) {
    return true;
  }
  const host = u.hostname.toLowerCase().replace(/\.+$/, '');
  if (!host) return false;
  for (const rawPattern of allowedDomains) {
    const p = String(rawPattern ?? '').trim().toLowerCase().replace(/\.+$/, '');
    if (!p) continue;
    if (p.startsWith('*.')) {
      const suffix = p.slice(2);
      if (suffix && (host === suffix || host.endsWith('.' + suffix))) {
        return true;
      }
      continue;
    }
    if (p.startsWith('.')) {
      const bare = p.slice(1);
      if (bare && (host === bare || host.endsWith('.' + bare))) {
        return true;
      }
      continue;
    }
    if (host === p || host.endsWith('.' + p)) {
      return true;
    }
  }
  return false;
}
