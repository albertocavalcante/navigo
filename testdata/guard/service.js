fetch("/sink/service-firstline", { method: "POST", body: "b" }).catch(() => {});
importScripts("/lib.js");
sends("service");
addEventListener("install", (e) => { skipWaiting(); sends("service-install"); });
addEventListener("activate", (e) => e.waitUntil(clients.claim()));
addEventListener("fetch", (e) => {
  if (new URL(e.request.url).pathname !== "/answered-by-service") return;
  fetch("/sink/service-onfetch", { method: "POST", body: "b" }).catch(() => {});
  e.respondWith(new Response("ok"));
});
