// Service worker for the lidless phone page: shows Web Push notifications and opens the
// right task on tap. No fetch handler and no caching: the page always comes from the board.
'use strict';
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => e.waitUntil(self.clients.claim()));

self.addEventListener('push', e => {
  let d = {};
  try { d = e.data ? e.data.json() : {}; } catch (_) { d = {body: e.data.text()}; }
  const o = {body: d.body || '', icon: '/icon-192.png', badge: '/icon-192.png', data: {url: d.url || '/'}};
  if (d.tag) { o.tag = d.tag; o.renotify = true; }
  e.waitUntil(self.registration.showNotification(d.title || 'lidless', o));
});

self.addEventListener('notificationclick', e => {
  e.notification.close();
  const url = new URL((e.notification.data && e.notification.data.url) || '/', self.location.origin);
  e.waitUntil((async () => {
    if (url.origin === self.location.origin) {
      const wins = await self.clients.matchAll({type: 'window', includeUncontrolled: true});
      for (const w of wins) {
        if (new URL(w.url).origin !== url.origin) continue;
        await w.focus();
        w.postMessage({open: url.href});
        return;
      }
    }
    await self.clients.openWindow(url.href);
  })());
});

const b64 = s => {
  s = s.replace(/-/g, '+').replace(/_/g, '/');
  return Uint8Array.from(atob(s + '='.repeat((4 - s.length % 4) % 4)), c => c.charCodeAt(0));
};
const post = (p, body) => fetch(p, {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)});

// The push service rotated the subscription: tell the board about the new one.
self.addEventListener('pushsubscriptionchange', e => {
  e.waitUntil((async () => {
    let sub = e.newSubscription;
    if (!sub) {
      const k = await (await fetch('/api/push/key')).json();
      sub = await self.registration.pushManager.subscribe({userVisibleOnly: true, applicationServerKey: b64(k.key)});
    }
    if (e.oldSubscription) await post('/api/push/unsubscribe', {endpoint: e.oldSubscription.endpoint});
    await post('/api/push/subscribe', sub.toJSON());
  })());
});
