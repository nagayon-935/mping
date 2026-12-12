import { test } from "node:test";
import assert from "node:assert/strict";
import { createActions } from "../static/js/actions.js";
import { healthTransition } from "../static/js/health_text.js";
import { createRecentEvents } from "../static/js/inspect_events.js";
import { createLog, eventKinds, filterEvents, kindLabel } from "../static/js/log.js";
import { formatEventMessage, formatTime } from "../static/js/time.js";

test("health transitions identify each level from the message prefix", () => {
  for (const [kind, message, expected] of [
    ["health", "ok: Within thresholds", { level: "ok", reason: "Within thresholds" }],
    ["health", "warn:High jitter", { level: "warn", reason: "High jitter" }],
    ["health", "crit: Timeout", { level: "crit", reason: "Timeout" }],
    ["health", "pending: Waiting", { level: "pending", reason: "Waiting" }],
    ["ping", "crit: Timeout", null],
    ["health", "Went crit: Timeout", null],
  ]) assert.deepEqual(healthTransition({ kind, message }), expected);
});

test("event kinds and case-insensitive host filters use the retained events", () => {
  const events = [
    { kind: "ping", host: "Router-A" }, { kind: "health", host: "Router-A" },
    { kind: "route", host: "Router-B" }, { kind: "recovery", host: "example.com" },
  ];
  assert.deepEqual(eventKinds(events), ["", "health", "ping", "recovery", "route"]);
  assert.deepEqual(eventKinds([], "ping"), ["", "health", "ping"]);
  for (const [kind, host, indexes] of [
    ["", "", [0, 1, 2, 3]], ["health", "  ROUTER-a ", [1]], ["", "router", [0, 1, 2]], ["ping", "example", []],
  ]) assert.deepEqual(filterEvents(events, kind, host), indexes.map(i => events[i]));
});

test("repeated events put count and last time in one pair of parentheses", () => {
  const event = { message: "Request timeout", last_at: "2026-11-25T12:10:00+09:00" };
  assert.equal(formatEventMessage({ ...event, count: 1 }), "Request timeout");
  assert.equal(formatEventMessage({ ...event, count: 28 }), `Request timeout (28 times, last ${formatTime(event.last_at)})`);
});

test("event kind filters have readable labels", () => {
  for (const [kind, label] of [
    ["dns", "DNS"], ["health", "Health changes only"], ["", "All events"], ["route", "Route"],
  ]) assert.equal(kindLabel(kind), label);
});

test("Log renders health chips and applies and clears in-memory filters", async (t) => {
  function node() {
    return {
      style: {}, children: [], attrs: {}, listeners: {},
      setAttribute(key, value) { this.attrs[key] = value; },
      append(...children) { this.children.push(...children); },
      replaceChildren(...children) { this.children = children; },
      querySelector() { return null; },
      addEventListener(type, listener) { this.listeners[type] = listener; },
      focus() { this.focused = true; },
    };
  }
  const original = Object.getOwnPropertyDescriptor(globalThis, "document");
  Object.defineProperty(globalThis, "document", {
    configurable: true, value: { hidden: false, createElement: node, addEventListener() {} },
  });
  t.after(() => original ? Object.defineProperty(globalThis, "document", original) : delete globalThis.document);
  t.mock.method(globalThis, "setInterval", (_, interval) => assert.equal(interval, 5000));
  t.mock.method(globalThis, "fetch", async (url) => {
    assert.equal(url, "api/v1/events?limit=200");
    return {
      ok: true,
      json: async () => ({ events: [
        { kind: "health", message: "warn: Jitter", host: "Router-A", at: "2026-11-25T03:10:00Z" },
        { kind: "ping", message: "Request timeout", host: "Router-B", at: "2026-11-25T03:09:59Z" },
      ] }),
    };
  });

  const dom = { body: node(), status: node(), kind: node(), host: node(), clear: node() };
  dom.clear.hidden = true;
  const drawn = new Promise(resolve => { dom.requestRender = resolve; });
  const log = createLog(dom);
  log.activate(true);
  await drawn;
  log.render();
  const rows = () => dom.body.children[0].children[0].children[2].children;
  assert.match(dom.status.textContent, /Showing 2 of 2/);
  assert.equal(dom.clear.hidden, true);
  const [healthRow] = rows();
  assert.equal(healthRow.className, "lvl-warn");
  const [chip] = healthRow.children[2].children;
  assert.equal(chip.className, "status lvl-warn");
  assert.equal(chip.children[1].textContent, "health");

  dom.kind.value = "health";
  dom.kind.listeners.change();
  log.render();
  assert.match(dom.status.textContent, /Showing 1 of 2/);
  assert.equal(dom.clear.hidden, false);
  assert.equal(rows().length, 1);
  dom.host.value = "router-b";
  dom.host.listeners.input();
  log.render();
  assert.match(dom.status.textContent, /Showing 0 of 2/);
  assert.equal(dom.body.children[0].textContent, "No events match these filters.");

  dom.clear.listeners.click();
  log.render();
  assert.equal(dom.kind.value, "");
  assert.equal(dom.host.value, "");
  assert.equal(dom.host.focused, true);
  assert.equal(dom.clear.hidden, true);
  assert.match(dom.status.textContent, /Showing 2 of 2/);
});

test("Log and Recent events display last_at (falling back to at) in the time column", async (t) => {
  function node(tag) {
    return {
      tag, style: {}, children: [], attrs: {}, listeners: {},
      setAttribute(key, value) { this.attrs[key] = value; },
      append(...children) { this.children.push(...children); },
      replaceChildren(...children) { this.children = children; },
      querySelector() { return null; },
      addEventListener(type, listener) { this.listeners[type] = listener; },
      focus() {},
    };
  }
  const original = Object.getOwnPropertyDescriptor(globalThis, "document");
  Object.defineProperty(globalThis, "document", {
    configurable: true, value: { hidden: false, createElement: node, addEventListener() {} },
  });
  t.after(() => original ? Object.defineProperty(globalThis, "document", original) : delete globalThis.document);
  t.mock.method(globalThis, "setInterval", () => {});
  const events = [
    { kind: "ping", message: "Request timeout", host: "Router-A", at: "2026-11-25T03:00:00Z", last_at: "2026-11-25T03:05:00Z", count: 4 },
    { kind: "ping", message: "Request timeout", host: "Router-B", at: "2026-11-25T03:02:00Z" },
  ];
  t.mock.method(globalThis, "fetch", async () => ({ ok: true, json: async () => ({ events }) }));

  const dom = { body: node("div"), status: node("p"), kind: node("select"), host: node("input"), clear: node("button") };
  const drawn = new Promise(resolve => { dom.requestRender = resolve; });
  const log = createLog(dom);
  log.activate(true);
  await drawn;
  log.render();
  const rows = dom.body.children[0].children[0].children[2].children;
  assert.equal(rows[0].children[0].children[0].attrs.datetime, "2026-11-25T03:05:00Z");
  assert.equal(rows[0].children[0].children[0].textContent, formatTime("2026-11-25T03:05:00Z"));
  assert.equal(rows[1].children[0].children[0].attrs.datetime, "2026-11-25T03:02:00Z");

  const recent = createRecentEvents({ isStopped: () => false });
  recent.show(1);
  await new Promise(resolve => setTimeout(resolve, 0));
  const items = recent.node.children[2].children;
  assert.equal(items[0].children[0].attrs.datetime, "2026-11-25T03:05:00Z");
  assert.equal(items[0].children[0].textContent, formatTime("2026-11-25T03:05:00Z"));
  assert.equal(items[1].children[0].attrs.datetime, "2026-11-25T03:02:00Z");
});

test("confirmReset wording distinguishes stopped reset from running reset", () => {
  let stopped = false;
  const opened = [];
  const actions = createActions({
    control: { allowed: true },
    confirmation: { open(opts) { opened.push(opts); } },
    notify() {},
    button: {},
    findTarget() {},
    isStopped: () => stopped,
    onDeleted() {},
    async onReset() {},
    async onMeasurementChange() {},
    afterChange() {},
  });
  actions.confirmReset();
  assert.match(opened[0].description, /all hosts and enabled monitors/i);
  stopped = true;
  actions.confirmReset();
  assert.match(opened[1].description, /port and HTTP.*kept/i);
});
