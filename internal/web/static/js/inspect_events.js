// "Recent events" in Summary: the selected host's latest events (the same
// records the Log page lists for every host), refreshed while Summary is open.
import { el, fetchJSON, statusChip } from "./dom.js";
import { createVisibilityPoller, loadErrorMsg, SESSION_ENDED_MSG } from "./poller.js";
import { healthTransition } from "./health_text.js";
import { formatEventMessage, formatTime } from "./time.js";

const RECENT_EVENTS = 6;
const REFRESH_MS = 5000;

/** A health transition ("crit: Jitter 50.5ms > 50.0ms") as level + text. */
export function describeEvent(event) {
  const health = healthTransition(event);
  const message = health ? health.reason : event.message;
  return {
    level: health ? health.level : null,
    kind: event.kind,
    text: formatEventMessage(event, message),
  };
}

/** Newest first, at most `limit`, from the server's oldest-first list. */
export function latestEvents(events, limit = RECENT_EVENTS) {
  return [...(events ?? [])].sort((a, b) => Date.parse(b.last_at ?? b.at) - Date.parse(a.last_at ?? a.at)).slice(0, limit);
}

export function createRecentEvents({ isStopped }) {
  const list = el("ol", { className: "event-list" });
  const status = el("p", { className: "pane-hint", text: "Loading…" });
  const node = el("section", { className: "inspect-section", attrs: { "data-section": "events" } },
    el("div", { className: "chart-head" }, el("h3", { text: "Recent events" }), el("span", { className: "spacer" }),
      el("a", { className: "chart-scale", text: "All events in Log", attrs: { href: "#log" } })),
    status, list);
  let targetId = null;
  let rendered = "";
  let inFlightId = null;

  const draw = (events) => {
    const key = JSON.stringify(events);
    if (key === rendered) return;
    rendered = key;
    const shown = latestEvents(events);
    status.hidden = shown.length > 0;
    status.textContent = "No events recorded for this host.";
    list.replaceChildren(...shown.map((event) => {
      const d = describeEvent(event);
      const shownAt = event.last_at || event.at;
      return el("li", {},
        el("time", { className: "event-time", text: formatTime(shownAt), attrs: { datetime: shownAt } }),
        el("span", { className: "event-kind" }, d.level ? statusChip(d.level) : el("span", { text: d.kind })),
        el("span", { className: "event-text", text: d.text }));
    }));
  };

  // A host selected while the tab was hidden loads as soon as it is shown.
  const refresh = createVisibilityPoller({
    intervalMs: REFRESH_MS,
    isActive: () => targetId != null,
    isStopped: () => isStopped(),
    onStopped: () => {
      if (rendered === "") {
        status.hidden = false;
        status.textContent = SESSION_ENDED_MSG;
      }
    },
    load: async (signal) => {
      const id = inFlightId = targetId;
      const body = await fetchJSON(`api/v1/targets/${encodeURIComponent(id)}/events`, signal);
      if (id === targetId) draw(body.events);
    },
    onError: (err) => {
      if (inFlightId === targetId && rendered === "") {
        status.hidden = false;
        status.textContent = loadErrorMsg(err);
      }
    },
    onFinally: () => {
      const id = inFlightId;
      inFlightId = null;
      if (targetId != null && targetId !== id) refresh();
    },
  });

  return {
    node,
    /** Follow a target (null when Summary is closed). */
    show(id) {
      if (id === targetId) return;
      targetId = id;
      rendered = "";
      list.replaceChildren();
      status.hidden = false;
      status.textContent = "Loading…";
      refresh();
    },
  };
}
