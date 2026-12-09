import { test } from "node:test";
import assert from "node:assert/strict";
import { bindDialogSubmit } from "../static/js/dialogs.js";

function mockTarget() {
  const listeners = new Map();
  return {
    addEventListener(type, fn) {
      const list = listeners.get(type) ?? [];
      list.push(fn);
      listeners.set(type, list);
    },
    dispatch(type, event = {}) {
      return (listeners.get(type) ?? []).map((fn) => fn(event));
    },
  };
}

test("bindDialogSubmit prevents duplicate submits and restores controls on error", async () => {
  const dialog = mockTarget();
  const form = mockTarget();
  const submit = { disabled: false, textContent: "Save" };
  const extra = { disabled: false };
  let calls = 0;
  let release;
  const started = new Promise((resolve) => { release = resolve; });

  const task = bindDialogSubmit({
    dialog, form, submit,
    busyText: "Saving…",
    controls: () => [submit, extra],
    async run() {
      calls++;
      await started;
      throw new Error("boom");
    },
  });

  const submitEvent = { prevented: false, preventDefault() { this.prevented = true; } };
  const [first] = form.dispatch("submit", submitEvent);
  const [duplicate] = form.dispatch("submit", submitEvent);

  assert.equal(submitEvent.prevented, true);
  assert.equal(calls, 1);
  assert.equal(task.isBusy(), true);
  assert.equal(submit.disabled, true);
  assert.equal(extra.disabled, true);
  assert.equal(submit.textContent, "Saving…");

  await duplicate;
  release();
  await assert.rejects(first, /boom/);

  assert.equal(task.isBusy(), false);
  assert.equal(submit.disabled, false);
  assert.equal(extra.disabled, false);
  assert.equal(submit.textContent, "Save");
});

test("bindDialogSubmit aborts in-flight work on close when abortable", async () => {
  const dialog = mockTarget();
  const form = mockTarget();
  const submit = { disabled: false, textContent: "Verify" };
  let seenSignal = null;
  let resolveRun;

  bindDialogSubmit({
    dialog, form, submit,
    busyText: "Verifying…", idleText: "Enable controls",
    abortable: true,
    async run({ signal }) {
      seenSignal = signal;
      await new Promise((resolve) => { resolveRun = resolve; });
    },
  });

  const [pending] = form.dispatch("submit", { preventDefault() {} });
  assert.ok(seenSignal);
  assert.equal(seenSignal.aborted, false);

  dialog.dispatch("close");
  assert.equal(seenSignal.aborted, true);

  resolveRun();
  await pending;
  assert.equal(submit.textContent, "Enable controls");
});

test("bindDialogSubmit blocks Escape cancel while busy when blockCancel is set", async () => {
  const dialog = mockTarget();
  const form = mockTarget();
  const submit = { disabled: false, textContent: "Delete" };
  let resolveRun;

  bindDialogSubmit({
    dialog, form, submit,
    busyText: "Working…",
    blockCancel: true,
    async run() {
      await new Promise((resolve) => { resolveRun = resolve; });
    },
  });

  const beforeCancel = { prevented: false, preventDefault() { this.prevented = true; } };
  dialog.dispatch("cancel", beforeCancel);
  assert.equal(beforeCancel.prevented, false);

  const [pending] = form.dispatch("submit", { preventDefault() {} });
  const whileBusyCancel = { prevented: false, preventDefault() { this.prevented = true; } };
  dialog.dispatch("cancel", whileBusyCancel);
  assert.equal(whileBusyCancel.prevented, true);

  resolveRun();
  await pending;
  const afterCancel = { prevented: false, preventDefault() { this.prevented = true; } };
  dialog.dispatch("cancel", afterCancel);
  assert.equal(afterCancel.prevented, false);
});
