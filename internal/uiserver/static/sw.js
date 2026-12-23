/*
 * metis serve: stands in for Duck-UI's service worker, /sw.js.
 *
 * Duck-UI's worker answers every page load from its cache. A browser that
 * opened a metis on the same port before would then never send the link with
 * the token to metis, nor show the text that asks for it. This worker has no
 * fetch handler, so every request goes to metis.
 *
 * It is served without the token: a browser that still has Duck-UI's worker
 * must be able to replace it before the link can work.
 */

// The caches Duck-UI's worker fills. Another program may have used this port
// before, so other caches stay.
var DUCK_UI_CACHES = ["workbox-precache-", "duckui-", "duckdb-extensions", "pyodide", "jsdelivr-cdn"];

self.addEventListener("install", function () {
  self.skipWaiting();
});

self.addEventListener("activate", function (event) {
  event.waitUntil(replaceDuckUIWorker());
});

async function replaceDuckUIWorker() {
  var names = await caches.keys();
  await Promise.all(
    names
      .filter((name) => DUCK_UI_CACHES.some((prefix) => name.startsWith(prefix)))
      .map((name) => caches.delete(name)),
  );
  // Only pages Duck-UI's worker loaded are listed: a page of a browser new to
  // metis is not controlled by a worker yet. They came from the cache, so
  // load them again, from metis.
  var pages = await self.clients.matchAll({ type: "window" });
  for (var page of pages) {
    // Not awaited: the load waits for this worker to be active, which it is
    // only after this function returns.
    page.navigate(page.url).catch((error) => console.warn("metis: could not reload the page:", error));
  }
}
