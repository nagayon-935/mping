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
