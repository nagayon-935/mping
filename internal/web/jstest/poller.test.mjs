import { test } from "node:test";
import assert from "node:assert/strict";
import { createVisibilityPoller, loadErrorMsg, SESSION_ENDED_MSG } from "../static/js/poller.js";

function withMockBrowser(t, { hidden = false } = {}) {
  const listeners = {};
  const intervals = [];
  const doc = {
    hidden,
    addEventListener(type, fn) { (listeners[type] ??= []).push(fn); },
  };
  const originalDoc = Object.getOwnPropertyDescriptor(globalThis, "document");
  Object.defineProperty(globalThis, "document", { configurable: true, value: doc });
  t.after(() => originalDoc ? Object.defineProperty(globalThis, "document", originalDoc) : delete globalThis.document);
  t.mock.method(globalThis, "setInterval", (fn, ms) => { intervals.push({ fn, ms }); return intervals.length; });
  return { doc, listeners, intervals };
}

test("createVisibilityPoller gates on active, hidden, stopped, and in-flight pending", async (t) => {
  const { doc, listeners, intervals } = withMockBrowser(t);
  let active = false;
  let stopped = false;
  let loads = 0;
  let stoppedCalls = 0;
  let finallyCalls = 0;
  let release;

  const refresh = createVisibilityPoller({
    intervalMs: 5000,
    isActive: () => active,
    isStopped: () => stopped,
    onStopped: () => { stoppedCalls++; },
    load: () => {
      loads++;
      return new Promise((resolve) => { release = resolve; });
    },
    onFinally: () => { finallyCalls++; },
  });

  assert.equal(intervals.length, 1);
  assert.equal(intervals[0].ms, 5000);
  assert.equal(listeners.visibilitychange.length, 1);

  // Inactive: skips load and onStopped.
  await refresh();
  assert.equal(loads, 0);
  assert.equal(stoppedCalls, 0);

  // Hidden: skips load.
  active = true;
  doc.hidden = true;
  await refresh();
  assert.equal(loads, 0);

  // Visible and stopped: invokes onStopped without loading.
  doc.hidden = false;
  stopped = true;
  await refresh();
  assert.equal(stoppedCalls, 1);
  assert.equal(loads, 0);
  assert.equal(finallyCalls, 0);

  // Active and running: serializes concurrent refresh calls while pending.
  stopped = false;
  const first = refresh();
  await refresh();
  assert.equal(loads, 1);
  release();
  await first;
  assert.equal(finallyCalls, 1);
});

test("createVisibilityPoller routes load errors to onError and runs onFinally", async (t) => {
  withMockBrowser(t);
  let seenErr = null;
  let finallyCalls = 0;

  const refresh = createVisibilityPoller({
    intervalMs: 1000,
    load: async () => { throw new Error("HTTP 503"); },
    onError: (err) => { seenErr = loadErrorMsg(err); },
    onFinally: () => { finallyCalls++; },
  });

  await refresh();
  assert.equal(seenErr, "Couldn't load events: HTTP 503");
  assert.equal(finallyCalls, 1);
  assert.equal(SESSION_ENDED_MSG, "Session ended — events are not available.");
});
