// Runs in the guard's own tab; see Browser.Guard. It pauses every request of the
// browser and lets one go only when Go says so. With no answer, it stops it. When
// Go is gone, it closes the browser.
async (cdp, ask, ownTarget, canary, holdMs, maxBody, maxEvent) => {
  const calls = new Map();
  const held = new Map();
  let nextCall = 1;
  let nextHeld = 1;
  let sessionId;
  let leaving = false;

  const call = (method, params) => new Promise((resolve, reject) => {
    const id = nextCall++;
    calls.set(id, { resolve, reject });
    cdp.send(JSON.stringify({ id, method, params, sessionId }));
  });

  const settle = async (id, allow) => {
    const request = held.get(id);
    if (!request) throw new Error("the request is no longer held");
    held.delete(id);
    clearTimeout(request.timer);
    const { requestId } = request;
    if (allow === true) await call("Fetch.continueRequest", { requestId });
    else await call("Fetch.failRequest", { requestId, errorReason: "BlockedByClient" });
  };

  // This tab may be the first to go when Chrome exits, and it holds the requests.
  // So everything else that can send has to be closed before that.
  const leave = async () => {
    if (leaving) return;
    leaving = true;
    for (const id of held.keys()) settle(id, false).catch(() => {});
    const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
    for (;;) {
      const { targetInfos } = await call("Target.getTargets", { filter: [{}] });
      const open = targetInfos.filter(({ targetId, type, url }) => targetId !== ownTarget &&
        !["browser", "browser_ui", "tab"].includes(type) && !url.startsWith("chrome-extension://"));
      if (open.length === 0) break;
      for (const { targetId } of open) await call("Target.closeTarget", { targetId }).catch(() => {});
      await pause(100);
    }
    await pause(1000); // a closed page may still send from its last handlers
    await call("Browser.close");
  };

  const hold = ({ requestId, request, resourceType }) => {
    const id = nextHeld++;
    const stop = () => settle(id, false).catch(() => {});
    held.set(id, { requestId, timer: setTimeout(stop, holdMs) });
    if (leaving) return stop();
    try {
      const entries = request.postDataEntries || [];
      let incomplete = Boolean(request.hasPostData) && entries.length === 0;
      let room = maxBody - (maxBody % 4);
      const body = [];
      for (const { bytes } of entries) {
        if (!bytes || bytes.length > room) incomplete = true;
        if (!bytes) continue;
        body.push(bytes.slice(0, room));
        room -= Math.min(room, bytes.length + ((4 - (bytes.length % 4)) % 4));
      }
      ask(JSON.stringify({
        id, body, incomplete,
        url: request.url + (request.urlFragment || ""),
        method: request.method,
        type: resourceType,
        headers: request.headers,
      }));
    } catch {
      stop();
    }
  };

  // Reading a very large event could crash this tab.
  const refuseLarge = (text) => {
    const at = Math.max(0, text.indexOf('"requestId"'));
    const start = text.slice(at, at + 100_000); // the body comes after the rest
    const read = (name) => JSON.parse(`"${(new RegExp(`"${name}":"((?:[^"\\\\]|\\\\.)*)"`).exec(start) || ["", ""])[1]}"`);
    const requestId = read("requestId");
    if (!requestId) return; // it stays held
    const id = nextHeld++;
    held.set(id, { requestId });
    settle(id, false).catch(() => {});
    ask(JSON.stringify({ id, url: read("url"), method: read("method"), headers: {}, incomplete: true, tooLarge: true }));
  };

  cdp.onmessage = (text) => {
    if (text.length > maxEvent) return refuseLarge(text);
    const message = JSON.parse(text);
    if (message.id) {
      const { resolve, reject } = calls.get(message.id);
      calls.delete(message.id);
      if (message.error) reject(new Error(message.error.message));
      else resolve(message.result);
    } else if (message.sessionId !== sessionId) {
      return;
    } else if (message.method === "Fetch.requestPaused") {
      hold(message.params);
    } else if (message.method === "Target.targetDestroyed" && message.params.targetId === canary) {
      leave();
    }
  };

  // disarm is for taking the guard away again when it could not be set.
  globalThis.navigoGuard = { alive: false, settle, leave, disarm: () => { leaving = true; } };

  sessionId = (await call("Target.attachToBrowserTarget")).sessionId;
  await call("Fetch.enable", { patterns: [{ urlPattern: "*" }] });
  await call("Target.setDiscoverTargets", { discover: true, filter: [{}] });
  const { targetInfos } = await call("Target.getTargets", { filter: [{}] });
  if (!targetInfos.some(({ targetId }) => targetId === canary)) throw new Error("the connection is not watched");
  globalThis.navigoGuard.alive = true;
  return true;
}
