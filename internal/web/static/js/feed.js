// Live SSE snapshot stream and periodic RTT history synchronization.
import { fetchJSON } from "./dom.js";

const HISTORY_EVERY_MS = 2000;

/**
 * @param {object} view shared dashboard view state
 * @param {{control: object, graphTools: object, renderControls: () => void,
 *   afterControlChange: () => void, scheduleRender: () => void,
 *   restoreSelection: () => void}} deps
 */
export function createLiveFeed(view, {
  control, graphTools, renderControls, afterControlChange, scheduleRender, restoreSelection,
}) {
  function applySnapshot(body) {
    // The window choices depend on the probe interval, which a hosts-file
    // reload can change.
    const intervalChanged = view.meta?.interval_ms !== body.meta.interval_ms;
    const hadData = [...view.series.values()].some((s) => s?.length > 0);
    view.snapshot = body.snapshot;
    view.meta = body.meta;
    view.state = body.state;
    renderControls();
    if (intervalChanged) {
      graphTools.updateWindows(view.meta.interval_ms);
      refreshHistory();
    } else if (!hadData && body.snapshot.targets.some((t) => t.recv + t.loss > 0)) {
      refreshHistory();
    }
    scheduleRender();
    restoreSelection();
  }

  function connect() {
    const stream = new EventSource("api/v1/stream");
    stream.addEventListener("open", () => {
      view.connected = true;
      control.refresh().then(afterControlChange);
      scheduleRender();
    });
    stream.addEventListener("snapshot", (e) => {
      try {
        applySnapshot(JSON.parse(e.data));
      } catch (err) {
        console.error("mping: bad snapshot event", err);
      }
    });
    stream.addEventListener("error", () => {
      // EventSource retries on its own; once mping reports "stopped" the
      // server is going away for good, so stop retrying.
      view.connected = false;
      if (view.state === "stopped") stream.close();
      scheduleRender();
    });
  }

  // Only the newest history request may update the view: an older one that
  // finishes last (or was issued before a range change or reset) is aborted
  // and its response ignored.
  let historyGeneration = 0;
  let historyAbort = null;

  async function refreshHistory() {
    if (document.hidden || !view.snapshot || !view.window || view.state === "stopped") return;
    const generation = ++historyGeneration;
    historyAbort?.abort();
    const abort = (historyAbort = new AbortController());
    try {
      const body = await fetchJSON(`api/v1/history?n=${view.window.points}`, abort.signal);
      if (generation !== historyGeneration) return;
      view.series = new Map(body.targets.map((s) => [s.id, s.samples?.length ? s.samples : s.rtt_ms]));
      const captured = body.captured_at || body.targets[0]?.captured_at;
      view.historyNow = captured ? Date.parse(captured) : Date.now();
      scheduleRender();
    } catch {
      // Transient (e.g. mping between reloads); the next tick retries.
    }
  }

  async function reloadSnapshot() {
    try {
      applySnapshot(await fetchJSON("api/v1/snapshot"));
    } catch {
      // The stream delivers the same state shortly.
    }
  }

  function start() {
    connect();
    setInterval(refreshHistory, HISTORY_EVERY_MS);
    document.addEventListener("visibilitychange", refreshHistory);
  }

  return { start, connect, refreshHistory, reloadSnapshot };
}
