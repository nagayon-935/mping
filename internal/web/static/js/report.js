import { bindDialogSubmit, fieldError } from "./dialogs.js";

/** A download name, never a filesystem path. Keep the selected format's suffix. */
export function reportFilename(raw, format) {
  if (!["json", "csv"].includes(format)) return { error: "Choose JSON or CSV." };
  const name = String(raw ?? "").trim();
  if (!name) return { error: "Enter a file name." };
  if (/[/\\\x00-\x1f\x7f]/.test(name)) return { error: "Use a file name without folders or control characters." };
  const base = name.replace(/\.(json|csv)$/i, "");
  if (!base || /^\.+$/.test(base)) return { error: "Enter a file name." };
  return { filename: `${base}.${format}` };
}

/** The dialog survives snapshots, so typing and format choices stay stable. */
export function createReportDialog(dom) {
  const error = (message) => fieldError(dom.error, dom.name, message);
  dom.format.addEventListener("change", () => {
    const result = reportFilename(dom.name.value, dom.format.value);
    if (result.filename) dom.name.value = result.filename;
    error();
  });
  dom.name.addEventListener("input", () => error());
  const task = bindDialogSubmit({
    dialog: dom.dialog, form: dom.form, submit: dom.submit,
    busyText: "Downloading…", idleText: "Download",
    controls: () => [dom.submit, dom.format, dom.name],
    abortable: true,
    beforeSubmit() {
      const result = reportFilename(dom.name.value, dom.format.value);
      if (result.error) { error(result.error); dom.name.focus(); return null; }
      dom.name.value = result.filename;
      error();
      return result.filename;
    },
    async run({ payload: filename, signal }) {
      const response = await dom.download(dom.format.value, filename, { signal });
      if (signal.aborted) return;
      if (response.ok) dom.dialog.close();
      else {
        error(response.error);
        dom.onError(response.error);
      }
    },
  });
  const cancel = () => { task.abort(); if (dom.dialog.open) dom.dialog.close(); };
  dom.cancel.addEventListener("click", cancel);
  return {
    open() {
      if (!dom.canControl() || dom.dialog.open || task.isBusy()) return;
      error();
      dom.dialog.showModal();
      dom.name.select();
    },
    close: cancel,
  };
}
