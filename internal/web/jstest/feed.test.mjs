import { test } from "node:test";
import assert from "node:assert/strict";
import { createLiveFeed } from "../static/js/feed.js";

function setup(t) {
  const pending = [];
  const define = (name, value) => {
    const original = Object.getOwnPropertyDescriptor(globalThis, name);
    Object.defineProperty(globalThis, name, { configurable: true, writable: true, value });
    t.after(() => (original ? Object.defineProperty(globalThis, name, original) : delete globalThis[name]));
  };
  define("document", { hidden: false, addEventListener() {} });
  define("fetch", (url, { signal } = {}) => new Promise((resolve, reject) => {
    const entry = { url, resolve: (body) => resolve({ ok: true, json: async () => body }) };
    signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
    pending.push(entry);
  }));
  const view = {
    snapshot: { targets: [] }, window: { points: 10 }, state: "running", series: new Map(), historyNow: 0,
  };
  const feed = createLiveFeed(view, {
    control: {}, graphTools: {}, renderControls() {}, afterControlChange() {},
    scheduleRender() {}, restoreSelection() {},
  });
  return { view, feed, pending };
}

const history = (captured, rtt) => ({ captured_at: captured, targets: [{ id: 1, rtt_ms: [rtt] }] });

test("an older history response finishing last does not overwrite the newer view", async (t) => {
  const { view, feed, pending } = setup(t);
  const first = feed.refreshHistory();
  const second = feed.refreshHistory();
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
  view.series = new Map();
  const fresh = feed.refreshHistory();
  pending[1].resolve(history("2026-01-01T00:00:05Z", 5));
  await fresh;
  assert.deepEqual(view.series.get(1), [5]);
  pending[0].resolve(history("2026-01-01T00:00:00Z", 1));
  await stale;
  assert.deepEqual(view.series.get(1), [5]);
});
