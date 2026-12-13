// Live SSE snapshot stream and periodic RTT history synchronization.
import { fetchJSON } from "./dom.js";

const HISTORY_EVERY_MS = 2000;
// A history request that has not answered by then is aborted and no longer
// shared, so one hung connection cannot stall every later refresh.
const HISTORY_TIMEOUT_MS = 10000;

/**
 * @param {object} view shared dashboard view state
 * @param {{control: object, graphTools: object, renderControls: () => void,
 *   afterControlChange: () => void, scheduleRender: () => void,
 *   restoreSelection: () => void,
 *   timers?: {setTimeout: Function, clearTimeout: Function}}} deps
 */
export function createLiveFeed(view, {
  control, graphTools, renderControls, afterControlChange, scheduleRender, restoreSelection,
  timers = { setTimeout: (fn, ms) => setTimeout(fn, ms), clearTimeout: (id) => clearTimeout(id) },
}) {
  const initialHistoryNow = view.historyNow;
  function applySnapshot(body) {
    // The window choices depend on the probe interval, which a hosts-file
    // reload can change.
    const hadSnapshot = Boolean(view.snapshot);
    const intervalChanged = view.meta?.interval_ms !== body.meta.interval_ms;
    const hadData = [...view.series.values()].some((s) => s?.length > 0);
    view.snapshot = body.snapshot;
    view.meta = body.meta;
    view.state = body.state;
    renderControls();
    if (!hadSnapshot && !control.allowed && typeof control.refresh === "function") {
      control.refresh().then(afterControlChange);
    }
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

  // Only the newest history request may update the view: a same-range refresh
  // shares the in-flight request instead of aborting it, while a range change
  // or reset aborts it and advances the generation so late responses are ignored.
  let historyGeneration = 0;
  let historyInFlight = null;

  function invalidateHistory() {
    historyGeneration++;
    historyInFlight?.abort.abort();
    historyInFlight = null;
  }

  function refreshHistory() {
    if (document.hidden || !view.snapshot || !view.window || view.state === "stopped") return Promise.resolve();
    const points = view.window.points;
    if (historyInFlight) {
      if (historyInFlight.points === points) return historyInFlight.promise;
      invalidateHistory();
    }
    const generation = ++historyGeneration;
    const abort = new AbortController();
    const timer = timers.setTimeout(() => {
      if (historyInFlight?.generation === generation) invalidateHistory();
      else abort.abort();
    }, HISTORY_TIMEOUT_MS);
    const promise = (async () => {
      try {
        const body = await fetchJSON(`api/v1/history?n=${points}`, abort.signal);
        if (generation !== historyGeneration) return;
        view.series = new Map(body.targets.map((s) => [s.id, s.samples?.length ? s.samples : s.rtt_ms]));
        const captured = body.captured_at || body.targets[0]?.captured_at;
        view.historyNow = captured ? Date.parse(captured) : Date.now();
        scheduleRender();
      } catch {
        // Transient (e.g. mping between reloads); the next tick retries.
      } finally {
        timers.clearTimeout(timer);
        if (historyInFlight?.generation === generation) historyInFlight = null;
      }
    })();
    historyInFlight = { points, generation, abort, promise };
    return promise;
  }

  function resetHistory() {
    invalidateHistory();
    view.series = new Map();
    view.historyNow = initialHistoryNow;
    return refreshHistory();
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

  return { start, connect, refreshHistory, resetHistory, reloadSnapshot };
}
