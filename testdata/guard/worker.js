const who = new URL(location).searchParams.get("who");
fetch(`/sink/${who}-firstline`, { method: "POST", body: "b" }).catch(() => {});
importScripts("/lib.js");
sends(who);
if (who === "worker") new Worker("/worker.js?who=nested");
if (who === "ticker") setInterval(() => sends(who), 20);
