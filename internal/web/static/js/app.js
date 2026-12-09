// One SSE stream drives the monitoring workspace and independent global pages.
import { $, el, readSession, replaceTableContent, selectionWithin, writeSession } from "./dom.js";
import { createLiveFeed } from "./feed.js";
import { createNavigation } from "./navigation.js";
import { createInspect } from "./inspect.js";
import { createLog } from "./log.js";
import { createActivity } from "./activity.js";
import { httpFor } from "./checks.js";
import { createControl } from "./control.js";
import { createReportDialog } from "./report.js";
import { createAddDialog, createAuthDialog, createConfirmation, createNotice } from "./dialogs.js";
import { installShortcuts } from "./shortcuts.js";
import { createActions } from "./actions.js";
import { measurementState, renderHeader } from "./header.js";
import { createMonitorToolbar } from "./toolbar.js";
import { createTargetOrder } from "./workspace.js";
import { createWorkspaceView } from "./workspace_view.js";
import { createGraphTools } from "./graph_tools.js";

const SHORTCUTS_KEY = "mping.shortcuts";

// Must run before anything reads location.hash: it consumes "#token=".
const control = createControl();
const notify = createNotice({ node: $("notice"), text: $("notice-message"), dismiss: $("dismiss-notice") });

const view = {
  snapshot: null,
  meta: null,
  state: null,
  connected: false,
  filter: "",
  selectedId: null,
  series: new Map(), // id -> samples for the Summary chart window (sparklines use its last minute)
  windows: [],
  window: null,
  inspectOpen: false,
  historyNow: null,
  page: "monitor",
  status: "all",
  sort: { key: "config", direction: "asc" },
  focusedId: null,
};

const {
  hasTarget, renderPages, toggleTarget, focusRow, selectTarget, clearSelection,
  showMonitorPage, readPage, restoreSelection,
} = createNavigation(view, scheduleRender, () => inspect.clear());

const inspect = createInspect({
  host: $("inspect-host"),
  pill: $("inspect-pill"),
  target: $("inspect-target"),
  body: $("inspect-body"),
  canControl: () => control.allowed,
  isStopped: () => view.state === "stopped",
  actionsFor(t) {
    if (!control.allowed) return null;
    const button = el("button", { className: "btn btn-danger", text: `Delete ${t.host}`, attrs: { type: "button" } });
    button.addEventListener("click", () => actions.deleteTarget(t.id));
    return button;
  },
});

const activity = createActivity({
  body: $("activity-body"),
  onSelect: selectTarget,
  isStopped: () => view.state === "stopped",
  requestRender: scheduleRender,
});

const log = createLog({
  body: $("log-body"),
  status: $("log-status"),
  kind: $("log-kind"),
  host: $("log-host-filter"),
  clear: $("clear-log-filters"),
  requestRender: scheduleRender,
  isStopped: () => view.state === "stopped",
});

const report = createReportDialog({
  dialog: $("report-dialog"), form: $("report-form"), format: $("report-format"),
  name: $("report-name"), error: $("report-error"), cancel: $("cancel-report"), submit: $("download-report"),
  download: (...args) => control.downloadReport(...args),
  canControl: () => control.allowed,
  onError(message) {
    if (!control.allowed) notify(message, true);
    renderControls();
  },
});

const confirmation = createConfirmation({
  dialog: $("confirm-dialog"), form: $("confirm-form"), title: $("confirm-title"), description: $("confirm-description"),
  error: $("confirm-error"), cancel: $("confirm-cancel"), submit: $("confirm-action"),
});

const auth = createAuthDialog({
  dialog: $("auth-dialog"), form: $("auth-form"), token: $("auth-token"), show: $("auth-show"),
  error: $("auth-error"), submit: $("auth-submit"), explanation: $("readonly-explanation"),
}, {
  control,
  onEnabled() {
    notify("Browser controls enabled.");
    afterControlChange();
  },
});

const addHost = createAddDialog({
  dialog: $("add-dialog"), form: $("add-form"), host: $("add-host"), error: $("add-error"), submit: $("add-submit"),
}, { control, notify, onChange: afterControlChange, requestAuth: auth.open });

const actions = createActions({
  control, confirmation, notify,
  button: $("measurement-action"),
  findTarget: (id) => view.snapshot?.targets.find((t) => t.id === id),
  isStopped: () => ["stopped", "finished"].includes(measurementState(view)),
  onDeleted(target) {
    if (view.selectedId === target.id) clearSelection();
    requestAnimationFrame(() => $("filter").focus());
  },
  async onReset() {
    view.series = new Map();
    await feed.refreshHistory();
  },
  async onMeasurementChange(ok) {
    if (ok) await feed.reloadSnapshot();
    await feed.refreshHistory();
  },
  afterChange: afterControlChange,
});

const toolbar = createMonitorToolbar(view, {
  filter: $("filter"), status: $("status-filter"), summary: $("summary"), order: $("sort-order"),
  refresh: $("refresh-sort"), clear: $("clear-filter"), empty: $("empty-action"), table: $("targets"),
}, {
  requestRender: scheduleRender,
  onOrderChange: refreshOrder,
  onStatusChange() {
    if (view.page !== "monitor") showMonitorPage();
    else scheduleRender();
  },
  openAddHost: addHost.open,
});

const workspace = createWorkspaceView({
  inspect, activity, selectTarget: toggleTarget, sortColumn: toolbar.sortColumn,
  canControl: () => control.allowed,
  renderUnlessSelecting: unlessSelecting,
  selectedId: () => view.selectedId,
});

const graphTools = createGraphTools(view, { window: inspect.windowSelect }, {
  refreshHistory: () => feed.refreshHistory(),
});

const feed = createLiveFeed(view, {
  control, graphTools, renderControls, afterControlChange, scheduleRender, restoreSelection,
});

// --- Target ordering ----------------------------------------------------

const targetOrder = createTargetOrder();

function refreshOrder() {
  if (!view.snapshot) return;
  targetOrder.refresh(view);
  scheduleRender();
}

// --- Rendering -------------------------------------------------------------

// Rebuilding a table or the inspect pane drops any text the user is
// selecting, so those parts wait while a selection is open inside them;
// "selectionchange" re-runs the render once it is cleared.
let heldBySelection = false;

function unlessSelecting(node, render) {
  if (selectionWithin(node)) heldBySelection = true;
  else render();
}

function renderBody() {
  heldBySelection = false;
  renderPages(log, activity);
  if (view.page === "log") {
    unlessSelecting($("log-body"), log.render);
    return;
  }
  if (!view.snapshot) {
    $("targets-empty-message").textContent = view.connected ? "Waiting for the first measurement…" : "Connecting to mping…";
    $("empty-action").hidden = true;
    $("targets-empty").hidden = false;
    return;
  }
  if (view.selectedId != null && !hasTarget(view.selectedId)) {
    clearSelection(); // deleted, or gone after a reload
  }
  if (view.page === "http") unlessSelecting($("http-body"), renderHttpPage);
  else workspace.render(view, targetOrder.derive(view));
}

function renderHttpPage() {
  replaceTableContent($("http-body"), httpFor(view.snapshot.http_checks));
}

let renderQueued = false;
function scheduleRender() {
  if (renderQueued) return;
  renderQueued = true;
  requestAnimationFrame(() => {
    renderQueued = false;
    renderHeader(view);
    renderBody();
  });
}

document.addEventListener("selectionchange", () => {
  if (heldBySelection) scheduleRender();
});

// --- Controls --------------------------------------------------------------

function renderControls() {
  const on = control.allowed;
  $("measurement-controls").hidden = !on;
  $("open-auth").textContent = on ? "Controls on" : "Enable controls";
  $("open-auth").title = on ? "Browser controls are enabled for this tab." : "";
  $("open-auth").disabled = on;
  if (!on) {
    report.close();
    addHost.close();
    document.querySelector('#inspect-body [data-section="actions"]')?.remove();
  }
}

function afterControlChange() {
  renderControls();
  scheduleRender();
}

function initControls() {
  $("refresh-log").addEventListener("click", log.refresh);
  $("close-inspect").addEventListener("click", () => {
    clearSelection();
    $("filter").focus();
  });
  $("open-report").addEventListener("click", report.open);
  $("open-add").addEventListener("click", addHost.open);
  $("open-auth").addEventListener("click", auth.open);
  $("open-shortcuts").addEventListener("click", () => $("shortcuts-dialog").showModal());
  for (const button of document.querySelectorAll("[data-close]")) {
    button.addEventListener("click", () => $(button.dataset.close).close());
  }
  $("shortcuts-enabled").checked = readSession(SHORTCUTS_KEY) !== "false";
  $("shortcuts-enabled").addEventListener("change", () =>
    writeSession(SHORTCUTS_KEY, String($("shortcuts-enabled").checked)));
  $("measurement-action").addEventListener("click", actions.toggleMeasurements);

  const reset = el("button", { className: "btn btn-danger", text: "Reset stats", attrs: { type: "button", "aria-haspopup": "dialog" } });
  reset.addEventListener("click", actions.confirmReset);
  $("reset-slot").replaceChildren(reset);

  renderControls();
  control.refresh().then(afterControlChange);
}

// --- Keyboard shortcuts ----------------------------------------------------

function initShortcuts() {
  installShortcuts({
    table: $("targets"),
    filter: $("filter"),
    charactersEnabled: () => $("shortcuts-enabled").checked,
    canControl: () => control.allowed,
    focusFilter() {
      showMonitorPage();
      requestAnimationFrame(() => $("filter").focus());
    },
    openHelp: () => $("shortcuts-dialog").showModal(),
    openReport: report.open,
    deselect() {
      if (view.selectedId == null || view.page !== "monitor") return false;
      const id = view.selectedId;
      clearSelection();
      focusRow(id);
      return true;
    },
    deleteTarget: actions.deleteTarget,
  });
}

// --- Startup ---------------------------------------------------------------

// Which columns fit depends on each table's width, which changes with the
// window, the pane layout and the scrollbar, not only on "resize".
function rerenderOnWidthChange(node) {
  let width = 0;
  new ResizeObserver(([entry]) => {
    const next = Math.round(entry.contentRect.width);
    if (next !== width) {
      width = next;
      scheduleRender();
    }
  }).observe(node);
}
rerenderOnWidthChange($("targets").parentElement);
rerenderOnWidthChange($("mtr-table-wrap"));

toolbar.install();
initShortcuts();
graphTools.install();
window.addEventListener("hashchange", readPage);
readPage();
window.addEventListener("resize", scheduleRender);
initControls();
feed.start();
scheduleRender();
