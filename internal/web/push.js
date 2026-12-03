// Web Push state for the lidless phone page. No UI of its own: the Settings page reads
// window.lidlessPush.state() and calls toggle(); a "unopush" event on window says it changed.
(() => {
'use strict';
const ios = /iP(hone|ad|od)/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
const standalone = matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
const secure = window.isSecureContext;
const supported = secure && 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;

let info = {}, reg = null, sub = null, note = '', bad = false, busy = false, ready = false;

const b64 = s => {
  s = s.replace(/-/g, '+').replace(/_/g, '/');
  return Uint8Array.from(atob(s + '='.repeat((4 - s.length % 4) % 4)), c => c.charCodeAt(0));
};
const call = async (path, body) => {
  const r = await fetch(path, body === undefined ? {} : {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)});
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(j.error || r.statusText);
  return j;
};
const sameKey = (s, key) => {
  const k = s && s.options && s.options.applicationServerKey;
  if (!k || !key) return true;
  const a = new Uint8Array(k), b = b64(key);
  return a.length === b.length && a.every((v, i) => v === b[i]);
};
const emit = () => window.dispatchEvent(new Event('lidlesspush'));

// kind: on | off | blocked | ios | https | unsupported | loading
function base() {
  if (!secure) {
    if (info.https_url) return {kind: 'https', label: 'Needs https', text: 'Notifications work on the secure address of this board', link: info.https_url + '/' + location.hash};
    return {kind: 'https', label: 'Needs https', text: 'https is off on the board' + (info.https_error ? ': ' + info.https_error : '')};
  }
  if (!supported) {
    if (ios && !standalone) return {kind: 'ios', label: 'Add to Home Screen first', text: 'Tap Share, then Add to Home Screen, then open lidless from there'};
    return {kind: 'unsupported', label: 'Not supported', text: 'This browser cannot receive web push notifications'};
  }
  if (Notification.permission === 'denied') return {kind: 'blocked', label: 'Blocked', text: 'Blocked by the browser. Allow notifications for lidless in Settings, then reopen it'};
  if (!ready) return {kind: 'loading', label: 'Checking', text: 'Checking this device'};
  if (sub) return {kind: 'on', label: 'On', on: true, can: true, text: 'This device hears when a task finishes, fails or needs you'};
  return {kind: 'off', label: 'Off', can: true, text: 'Turn on to hear when a task finishes, fails or needs you'};
}
function state() {
  const s = base();
  return Object.assign({on: false, link: ''}, s, {can: !!s.can && !busy, busy, note, bad});
}

async function on() {
  // requestPermission first: iOS only allows it directly inside the tap
  const perm = await Notification.requestPermission();
  if (perm !== 'granted') { if (perm === 'default') note = 'Permission was not granted'; return; }
  reg = reg || await navigator.serviceWorker.register('/sw.js', {updateViaCache: 'none'});
  await navigator.serviceWorker.ready;
  if (!info.key) info = await call('/api/push/key');
  sub = await reg.pushManager.subscribe({userVisibleOnly: true, applicationServerKey: b64(info.key)});
  await call('/api/push/subscribe', sub.toJSON());
}

async function off() {
  const s = sub;
  sub = null;
  if (s) {
    await call('/api/push/unsubscribe', {endpoint: s.endpoint}).catch(() => {});
    await s.unsubscribe().catch(() => {});
  }
}

async function toggle() {
  if (busy || !base().can) return;
  busy = true; note = ''; bad = false;
  const p = sub ? off() : on(); // called synchronously so the permission prompt stays inside the tap
  emit();
  try { await p; } catch (e) { note = e.message || String(e); bad = true; }
  busy = false; emit();
}

window.lidlessPush = {state, toggle, info: () => info};

async function init() {
  try { info = await call('/api/push/key'); } catch (_) {}
  emit();
  if (supported) {
    navigator.serviceWorker.addEventListener('message', e => {
      if (e.data && e.data.open) location.href = e.data.open;
    });
    try {
      reg = await navigator.serviceWorker.register('/sw.js', {updateViaCache: 'none'});
      sub = await reg.pushManager.getSubscription();
      if (sub && !sameKey(sub, info.key)) { // the board's key changed: start over
        await sub.unsubscribe().catch(() => {});
        sub = null;
      }
      if (sub && Notification.permission === 'granted') await call('/api/push/subscribe', sub.toJSON()); // keep the board in sync
      else if (sub) sub = null;
    } catch (e) { note = e.message || String(e); bad = true; }
  }
  ready = true;
  emit();
}

init();
})();
