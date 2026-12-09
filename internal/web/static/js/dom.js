// Tiny browser helpers. Every piece of data goes in through textContent:
// host names, PTR records, AS org names and event messages can come from DNS
// or remote systems and must never be parsed as HTML.

import { STATUS_LABELS } from "./model.js";

/** Element by id. */
export const $ = (id) => document.getElementById(id);

/**
 * @param {string} tag
 * @param {{className?: string, text?: string, attrs?: Record<string, string>}} [opts]
 * @param {...Node} children
 */
export function el(tag, opts = {}, ...children) {
  const node = document.createElement(tag);
  if (opts.className) node.className = opts.className;
  if (opts.text != null) node.textContent = opts.text;
  for (const [k, v] of Object.entries(opts.attrs ?? {})) node.setAttribute(k, v);
  for (const c of children) if (c) node.append(c);
  return node;
}

const icons = { ok: "○", warn: "△", crit: "×", pending: "–", none: "–", stopped: "◼" };

export function statusLabel(level) {
  return STATUS_LABELS[level] ?? (level === "stopped" ? "Stopped" : "–");
}

/** Status as shape + label so it never relies on colour alone. */
export function statusChip(level, label = statusLabel(level)) {
  return el("span", { className: `status lvl-${level}` },
    el("span", { className: "status-icon", text: badgeIcon(level), attrs: { "aria-hidden": "true" } }),
    el("span", { text: label }));
}

export function badgeIcon(level) {
  return Object.hasOwn(icons, level) ? icons[level] : icons.none;
}

/** Replaces container's content while preserving outer and .table-wrap scroll offsets. */
export function replaceTableContent(container, ...nodes) {
  const top = container.scrollTop;
  const old = container.querySelector(".table-wrap");
  const left = old?.scrollLeft ?? 0;
  const innerTop = old?.scrollTop ?? 0;
  if (old && nodes.length === 1 && nodes[0]?.classList?.contains("table-wrap")) {
    old.replaceChildren(...nodes[0].childNodes);
    old.scrollLeft = left;
    old.scrollTop = innerTop;
  } else {
    container.replaceChildren(...nodes);
    const wrap = container.querySelector(".table-wrap");
    if (wrap) {
      wrap.scrollLeft = left;
      wrap.scrollTop = innerTop;
    }
  }
  if (top !== undefined) container.scrollTop = top;
}

/** Whether the user has text selected inside node (e.g. copying an IP). */
export function selectionWithin(node) {
  const sel = document.getSelection();
  if (!node || !sel || sel.isCollapsed || sel.rangeCount === 0) return false;
  return node.contains(sel.anchorNode) || node.contains(sel.focusNode);
}

/** Reads a CSS custom property from :root (theme-aware chart colours). */
export function cssVar(name) {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim();
}

export async function fetchJSON(url, signal) {
  const resp = await fetch(url, { headers: { Accept: "application/json" }, signal });
  if (!resp.ok) throw new Error(`${url}: HTTP ${resp.status}`);
  return resp.json();
}

/**
 * Per-tab UI preferences (filter, window, tab). Storage can be blocked
 * (privacy mode); the dashboard then falls back to its defaults.
 */
export function readSession(key) {
  try {
    return sessionStorage.getItem(key);
  } catch {
    return null;
  }
}

export function writeSession(key, value) {
  try {
    sessionStorage.setItem(key, value);
  } catch {
    // See readSession.
  }
}
