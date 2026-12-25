// Sends in every way that works in any kind of page or worker. Each URL ends in
// a name for what sent it.
globalThis.sends = (who, base = self.location.origin) => {
  const to = (how) => `${base}/sink/${who}-${how}`;
  const attempt = (send) => { try { send(); } catch {} };
  attempt(() => fetch(to("fetch"), { method: "POST", body: "b" }).catch(() => {}));
  attempt(() => fetch(to("keepalive"), { method: "POST", body: "b", keepalive: true }).catch(() => {}));
  attempt(() => { const x = new XMLHttpRequest(); x.open("POST", to("xhr")); x.send("b"); });
  attempt(() => navigator.sendBeacon(to("beacon"), "b"));
  attempt(() => new EventSource(to("events")));
};
