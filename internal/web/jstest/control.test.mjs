import { test } from "node:test";
import assert from "node:assert/strict";
import { createControl } from "../static/js/control.js";

const GOOD = "good-token-0123456789abcdef";
const BAD = "bad-token-0123456789abcdefgh";
const STORED = "stored-token-0123456789abcd";

function mockBrowser(t, { hash, stored, session }) {
  const storage = new Map(stored ? [["mping.token", stored]] : []);
  const define = (name, value) => {
    const original = Object.getOwnPropertyDescriptor(globalThis, name);
    Object.defineProperty(globalThis, name, { configurable: true, writable: true, value });
    t.after(() => (original ? Object.defineProperty(globalThis, name, original) : delete globalThis[name]));
  };
  define("location", { hash, pathname: "/", search: "", origin: "http://localhost:8080" });
  define("history", { replaceState() {} });
  define("localStorage", {
    getItem: (k) => storage.get(k) ?? null,
    setItem: (k, v) => storage.set(k, v),
    removeItem: (k) => storage.delete(k),
  });
  define("fetch", async (url, { headers }) => session(headers["X-Mping-Token"]));
  return storage;
}

const reply = (status, body) => ({ ok: status < 400, status, json: async () => body });

test("an unverified fragment token does not overwrite the stored token", async (t) => {
  const storage = mockBrowser(t, {
    hash: `#token=${BAD}`,
    stored: STORED,
    session: (tok) => (tok === STORED ? reply(200, { control: true }) : reply(200, { control: false })),
  });
  const control = createControl();
  assert.equal(storage.get("mping.token"), STORED, "stored before verification");
  assert.equal(await control.refresh(), true, "stored token still grants control");
  assert.equal(storage.get("mping.token"), STORED);
});

test("a fragment token is stored only after /session confirms it", async (t) => {
  const storage = mockBrowser(t, {
    hash: `#token=${GOOD}`,
    stored: STORED,
    session: (tok) => reply(200, { control: tok === GOOD }),
  });
  const control = createControl();
  assert.equal(storage.get("mping.token"), STORED);
  assert.equal(await control.refresh(), true);
  assert.equal(storage.get("mping.token"), GOOD);
});

test("a fragment token that cannot be verified is not persisted", async (t) => {
  const storage = mockBrowser(t, {
    hash: `#token=${GOOD}`,
    session: () => reply(502, {}),
  });
  const control = createControl();
  assert.equal(await control.refresh(), false);
  assert.equal(storage.has("mping.token"), false);
});

test("a 503 from /session keeps the candidate fragment token and succeeds on retry", async (t) => {
  let calls = 0;
  const seen = [];
  const storage = mockBrowser(t, {
    hash: `#token=${GOOD}`,
    session: (tok) => {
      seen.push(tok);
      calls++;
      return calls === 1 ? reply(503, { error: "starting" }) : reply(200, { control: tok === GOOD });
    },
  });
  const control = createControl();
  assert.equal(await control.refresh(), false);
  assert.equal(storage.has("mping.token"), false);
  assert.equal(await control.refresh(), true);
  assert.equal(storage.get("mping.token"), GOOD);
  assert.deepEqual(seen, [GOOD, GOOD]);
});

test("concurrent refresh calls are serialized so an older response cannot clear a verified token", async (t) => {
  const pending = [];
  const storage = mockBrowser(t, {
    hash: `#token=${GOOD}`,
    stored: STORED,
    session: (tok) => new Promise((resolve) => pending.push({ tok, resolve })),
  });
  const control = createControl();
  const first = control.refresh();
  const second = control.refresh();
  await Promise.resolve();
  assert.equal(pending.length, 1, "second refresh waits for the first /session check");
  pending[0].resolve(reply(503, { error: "starting" }));
  assert.equal(await first, false);
  await Promise.resolve();
  assert.equal(pending.length, 2, "second refresh runs after the first completes");
  assert.equal(pending[1].tok, GOOD, "candidate token was preserved across 503");
  pending[1].resolve(reply(200, { control: true }));
  assert.equal(await second, true);
  assert.equal(control.allowed, true);
  assert.equal(storage.get("mping.token"), GOOD);
});

test("a stale candidate refresh failing after a successful manual authenticate keeps control", async (t) => {
  const storage = mockBrowser(t, {
    hash: `#token=${BAD}`,
    session: () => reply(200, { control: true }),
  });
  let failStale;
  const staleFetch = new Promise((_, reject) => { failStale = reject; });
  const manualFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = (url, opts) => (++calls === 1 ? staleFetch : manualFetch(url, opts));
  const control = createControl();

  const refresh = control.refresh();
  await new Promise((resolve) => setImmediate(resolve)); // let the refresh start and block on its fetch
  const auth = await control.authenticate(GOOD);
  failStale(new Error("network down"));
  await refresh;

  assert.deepEqual(auth, { ok: true });
  assert.equal(control.allowed, true, "late failure of an outdated refresh must not revoke control");
  assert.equal(storage.get("mping.token"), GOOD);
});
