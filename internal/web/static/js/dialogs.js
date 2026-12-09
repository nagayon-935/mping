import { validateHost } from "./model.js";

// Transient message below the header. Successes fade on their own; errors
// stay (and are announced assertively) until dismissed.
const HIDE_AFTER_MS = 4000;

/**
 * @param {{node: HTMLElement, text: HTMLElement, dismiss: HTMLButtonElement}} dom
 * @returns {(message: string, isError?: boolean) => void}
 */
export function createNotice(dom) {
  let timer = null;
  const hide = () => {
    clearTimeout(timer);
    dom.node.hidden = true;
    dom.text.textContent = "";
  };
  dom.dismiss.addEventListener("click", hide);

  return function notify(message, isError = false) {
    clearTimeout(timer);
    dom.text.setAttribute("role", isError ? "alert" : "status");
    dom.text.setAttribute("aria-live", isError ? "assertive" : "polite");
    dom.text.textContent = message;
    dom.node.hidden = false;
    dom.node.classList.toggle("is-error", isError);
    if (!isError) timer = setTimeout(hide, HIDE_AFTER_MS);
  };
}

/**
 * Binds an async submit lifecycle to a <dialog> form: prevents concurrent
 * submits, swaps the submit button's busy label, disables controls until
 * settled, and optionally aborts in-flight requests or blocks Escape cancel.
 */
export function bindDialogSubmit({
  dialog, form, submit, busyText, idleText = null,
  controls = () => [submit], abortable = false, blockCancel = false,
  beforeSubmit = null, run,
}) {
  let busy = false;
  let controller = null;
  const abort = () => controller?.abort();
  const setDisabled = (disabled) => {
    for (const control of controls()) control.disabled = disabled;
  };

  dialog.addEventListener("cancel", (event) => {
    if (blockCancel && busy) event.preventDefault();
    else if (abortable) abort();
  });
  if (abortable) dialog.addEventListener("close", abort);

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (busy) return;
    let payload;
    if (beforeSubmit) {
      payload = beforeSubmit();
      if (payload == null) return;
    }
    busy = true;
    const active = abortable ? new AbortController() : null;
    controller = active;
    const label = idleText ?? submit.textContent;
    setDisabled(true);
    submit.textContent = busyText;
    try {
      await run({ payload, signal: active?.signal });
    } finally {
      busy = false;
      if (controller === active) controller = null;
      setDisabled(false);
      submit.textContent = label;
    }
  });

  return { isBusy: () => busy, abort };
}

// Confirmation for one irreversible control action (delete, stop...).
export function createConfirmation(dom) {
  let action = null;
  const task = bindDialogSubmit({
    dialog: dom.dialog, form: dom.form, submit: dom.submit,
    busyText: "Working…",
    controls: () => [dom.submit, dom.cancel],
    blockCancel: true,
    beforeSubmit: () => action,
    async run({ payload }) {
      try {
        const result = await payload();
        if (result.ok) dom.dialog.close();
        else { dom.error.textContent = result.error; dom.error.hidden = false; }
      } catch {
        dom.error.textContent = "Operation failed. Try again.";
        dom.error.hidden = false;
      }
    },
  });
  dom.cancel.addEventListener("click", () => { if (!task.isBusy()) dom.dialog.close(); });
  dom.dialog.addEventListener("close", () => { action = null; });
  return {
    open({ title, description, label, run }) {
      if (task.isBusy() || dom.dialog.open) return;
      action = run;
      dom.title.textContent = title;
      dom.description.textContent = description;
      dom.submit.textContent = label;
      dom.error.hidden = true;
      dom.error.textContent = "";
      dom.dialog.showModal();
      dom.cancel.focus();
    },
  };
}

// Dialogs that need the control session: enabling controls with a pasted
// token or URL, and adding a host. Both stay open on failure and show the
// error inline so the user can correct their input.

const AUTH_HELP = "Press b in mping's TUI and choose Copy URL, then paste it below. " +
  "You can also paste MPING_WEB_TOKEN for a headless run. Controls are verified without reloading this page.";

/** Shows or clears an inline error and the matching aria-invalid state. */
export function fieldError(error, input, message) {
  error.textContent = message ?? "";
  error.hidden = !message;
  if (message) input.setAttribute("aria-invalid", "true");
  else input.removeAttribute("aria-invalid");
}

/**
 * @param {object} dom auth dialog elements
 * @param {{control: object, onEnabled: () => void}} deps
 */
export function createAuthDialog(dom, { control, onEnabled }) {
  dom.explanation.textContent = AUTH_HELP;
  dom.dialog.addEventListener("close", () => { dom.token.value = ""; });
  dom.show.addEventListener("change", () => { dom.token.type = dom.show.checked ? "text" : "password"; });
  dom.token.addEventListener("input", () => fieldError(dom.error, dom.token));
  bindDialogSubmit({
    dialog: dom.dialog, form: dom.form, submit: dom.submit,
    busyText: "Verifying…", idleText: "Enable controls",
    abortable: true,
    async run({ signal }) {
      const result = await control.authenticate(dom.token.value, signal);
      if (signal.aborted) return;
      if (result.ok) {
        dom.dialog.close();
        onEnabled();
      } else {
        fieldError(dom.error, dom.token, result.error);
        dom.token.focus();
      }
    },
  });

  return {
    open() {
      if (control.allowed) return;
      dom.token.value = "";
      dom.token.type = "password";
      dom.show.checked = false;
      fieldError(dom.error, dom.token);
      dom.dialog.showModal();
    },
  };
}

/**
 * @param {object} dom add-host dialog elements
 * @param {{control: object, notify: (message: string, isError?: boolean) => void,
 *   onChange: () => void, requestAuth: () => void}} deps
 */
export function createAddDialog(dom, { control, notify, onChange, requestAuth }) {
  bindDialogSubmit({
    dialog: dom.dialog, form: dom.form, submit: dom.submit,
    busyText: "Adding…", idleText: "Add",
    beforeSubmit() {
      const checked = validateHost(dom.host.value);
      if (checked.error) {
        fieldError(dom.error, dom.host, checked.error);
        dom.host.focus();
        return null;
      }
      return checked.host;
    },
    async run({ payload: host }) {
      const result = await control.addHost(host);
      if (result.ok) {
        dom.dialog.close();
        dom.host.value = "";
        notify(`Added ${host}.`);
      } else {
        fieldError(dom.error, dom.host, result.error);
        if (!control.allowed) notify(result.error, true);
      }
      onChange();
    },
  });

  return {
    open() {
      if (!control.allowed) return requestAuth();
      fieldError(dom.error, dom.host);
      dom.dialog.showModal();
    },
    close: () => dom.dialog.close(),
  };
}
