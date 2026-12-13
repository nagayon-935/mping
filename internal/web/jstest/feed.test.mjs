import { test } from "node:test";
import assert from "node:assert/strict";
import { createLiveFeed } from "../static/js/feed.js";

function setup(t) {
  const pending = [];
  const timers = [];
  const define = (name, value) => {
    const original = Object.getOwnPropertyDescriptor(globalThis, name);
    Object.defineProperty(globalThis, name, { configurable: true, writable: true, value });
    t.after(() => (original ? Object.defineProperty(globalThis, name, original) : delete globalThis[name]));
  };
  define("document", { hidden: false, addEventListener() {} });
  define("fetch", (url, { signal } = {}) => new Promise((resolve) => {
    const entry = {
      url,
      aborted: false,
      resolve: (body) => resolve({ ok: true, json: async () => body }),
    };
    // Record abort without rejecting so late responses still exercise the generation check.
    signal?.addEventListener("abort", () => { entry.aborted = true; });
    pending.push(entry);
  }));
  const view = {
    snapshot: { targets: [] }, window: { points: 10 }, state: "running", series: new Map(), historyNow: null,
  };
  const feed = createLiveFeed(view, {
    control: {}, graphTools: {}, renderControls() {}, afterControlChange() {},
    scheduleRender() {}, restoreSelection() {},
    timers: {
      setTimeout: (fn, ms) => { timers.push({ fn, ms, cleared: false }); return timers.length - 1; },
      clearTimeout: (id) => { if (timers[id]) timers[id].cleared = true; },
    },
  });
  return { view, feed, pending, timers };
}

const history = (captured, rtt) => ({ captured_at: captured, targets: [{ id: 1, rtt_ms: [rtt] }] });

test("a same-range refresh shares the in-flight history request instead of aborting it", async (t) => {
  const { view, feed, pending } = setup(t);
  const first = feed.refreshHistory();
  const second = feed.refreshHistory();
  assert.equal(pending.length, 1);
  assert.equal(pending[0].aborted, false);
  pending[0].resolve(history("2026-01-01T00:00:01Z", 1));
  await Promise.all([first, second]);
  assert.equal(view.historyNow, Date.parse("2026-01-01T00:00:01Z"));
  assert.deepEqual(view.series.get(1), [1]);
});

test("an older history response finishing last does not overwrite the newer view", async (t) => {
  const { view, feed, pending } = setup(t);
  const first = feed.refreshHistory();
  view.window = { points: 20 };
  const second = feed.refreshHistory();
  assert.equal(pending.length, 2);
  assert.equal(pending[0].aborted, true);
  pending[1].resolve(history("2026-01-01T00:00:02Z", 2));
  await second;
  pending[0].resolve(history("2026-01-01T00:00:00Z", 1));
  await first;
  assert.equal(view.historyNow, Date.parse("2026-01-01T00:00:02Z"));
  assert.deepEqual(view.series.get(1), [2]);
});

test("a history response issued before a series reset is discarded", async (t) => {
  const { view, feed, pending } = setup(t);
  const stale = feed.refreshHistory();
  const fresh = feed.resetHistory();
  assert.equal(pending.length, 2);
  assert.equal(pending[0].aborted, true);
  pending[1].resolve(history("2026-01-01T00:00:05Z", 5));
  await fresh;
  assert.deepEqual(view.series.get(1), [5]);
  pending[0].resolve(history("2026-01-01T00:00:00Z", 1));
  await stale;
  assert.deepEqual(view.series.get(1), [5]);
});

test("resetting while the tab is hidden still invalidates an in-flight history request", async (t) => {
  const { view, feed, pending } = setup(t);
  const stale = feed.refreshHistory();
  view.historyNow = 1234;
  globalThis.document.hidden = true;
  await feed.resetHistory();
  assert.equal(pending.length, 1);
  assert.equal(pending[0].aborted, true);
  pending[0].resolve(history("2026-01-01T00:00:00Z", 1));
  await stale;
  assert.equal(view.series.size, 0);
  assert.equal(view.historyNow, null, "reset restores the initial historyNow");
});

test("a hung history request is dropped after the timeout instead of being shared forever", async (t) => {
  const { view, feed, pending, timers } = setup(t);
  feed.refreshHistory();
  feed.refreshHistory();
  assert.equal(pending.length, 1, "same-range refreshes share while within the deadline");
  assert.equal(timers.length, 1);

  timers[0].fn();

  assert.equal(pending[0].aborted, true, "the hung request is aborted");
  const retry = feed.refreshHistory();
  assert.equal(pending.length, 2, "a new request is issued after the timeout");
  pending[1].resolve(history("2026-01-01T00:00:03Z", 3));
  await retry;
  assert.deepEqual(view.series.get(1), [3]);
  assert.equal(timers[1].cleared, true, "a completed request clears its timer");
});
