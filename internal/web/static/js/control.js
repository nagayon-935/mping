// Control session: the per-launch token, the /session check, authorised
// requests, and in-place verification of pasted tokens.
import { el } from "./dom.js";
import { tokenFromHash } from "./model.js";

const TOKEN_KEY = "mping.token";
const TOKEN_HEADER = "X-Mping-Token";

function authHeaders(token) {
  return { [TOKEN_HEADER]: token ?? "" };
}

export function controlToken(raw, origin) {
  let value = String(raw ?? "").trim();
  if (/^https?:/i.test(value)) {
    try {
      const url = new URL(value);
      if (url.protocol !== "http:" || !["127.0.0.1", "localhost", "[::1]"].includes(url.hostname) ||
          (origin && url.port !== new URL(origin).port)) return null;
      value = tokenFromHash(url.hash) ?? "";
    } catch { return null; }
  }
  // Keep token rules in sync with CheckToken in internal/web/control.go.
  return /^[A-Za-z0-9._~-]{16,}$/.test(value) ? value : null;
}

function readStored() {
  try {
    return localStorage.getItem(TOKEN_KEY);
  } catch {
    return null; // storage blocked: the token then lives for this page only
  }
}

function store(token) {
  try {
    if (token) localStorage.setItem(TOKEN_KEY, token);
    else localStorage.removeItem(TOKEN_KEY);
  } catch {
    // See readStored.
  }
}

/**
 * Takes a token from "#token=" (then strips it from the address bar and
 * history so it is not bookmarked or shared by accident), else from storage.
 * localStorage is per origin, i.e. per mping port.
 */
export function createControl() {
  // A fragment token is only a candidate: it replaces the stored token once
  // /session confirms it, so a wrong URL cannot clobber a valid stored one.
  let pending = tokenFromHash(location.hash);
  if (pending) history.replaceState(null, "", location.pathname + location.search);
  let token = readStored();
  let allowed = false;
  let revision = 0;
  let refreshChain = Promise.resolve(false);

  const runRefresh = async () => {
    const version = revision;
    if (pending) {
      const candidate = pending;
      try {
        const resp = await fetch("api/v1/session", { headers: authHeaders(candidate) });
        const body = resp.ok ? await resp.json() : null;
        if (version !== revision) return allowed;
        if (body?.control === true) {
          pending = null;
          token = candidate;
          allowed = true;
          store(token);
          return true;
        }
        // A definite rejection drops the candidate; transient failures
        // (such as 503 while starting) keep it for the next refresh.
        if (resp.ok || resp.status === 403) pending = null;
        else return (allowed = false);
      } catch {
        // Unreachable: keep the candidate for the next refresh. An outdated
        // refresh must not revoke a token a manual authenticate has verified.
        if (version !== revision) return allowed;
        return (allowed = false);
      }
    }
    if (!token) return (allowed = false);
    try {
      const resp = await fetch("api/v1/session", { headers: authHeaders(token) });
      const valid = resp.ok && (await resp.json()).control === true;
      if (version !== revision) return allowed;
      allowed = valid;
      if (resp.ok && !valid) { token = null; store(null); }
    } catch {
      if (version === revision) allowed = false;
    }
    return allowed;
  };

  const parseErrorResponse = async (resp) => {
    let error = `HTTP ${resp.status}`;
    try {
      error = (await resp.json()).error ?? error;
    } catch {
      // Non-JSON error body; keep the status line.
    }
    if (resp.status === 403) {
      // A stale token from an earlier mping run: fall back to read-only.
      allowed = false;
      token = null;
      revision++;
      store(null);
    }
    return { ok: false, error };
  };

  const request = async (method, path, body) => {
    const headers = authHeaders(token);
    if (body !== undefined) headers["Content-Type"] = "application/json";
    let resp;
    try {
      resp = await fetch(path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    } catch (err) {
      return { ok: false, error: `mping is unreachable (${err.message})` };
    }
    if (resp.ok) return { ok: true };
    return parseErrorResponse(resp);
  };

  return {
    get allowed() { return allowed; },
    /** Asks the server whether this page may make changes. */
    refresh() {
      refreshChain = refreshChain.then(runRefresh, runRefresh);
      return refreshChain;
    },
    async authenticate(raw, signal) {
      const candidate = controlToken(raw, location.origin);
      if (!candidate) return { ok: false, error: "Paste the control token or the URL copied from mping's b menu (same port)." };
      const version = ++revision;
      try {
        const resp = await fetch("api/v1/session", { headers: authHeaders(candidate), signal });
        if (!resp.ok) return { ok: false, error: `Couldn't verify controls (HTTP ${resp.status}). Try again.` };
        const body = await resp.json();
        if (signal?.aborted || version !== revision) return { ok: false, cancelled: true };
        if (!body.control) return { ok: false, error: "Token not accepted by this mping session. Copy the current URL from the TUI's b menu." };
        pending = null;
        token = candidate;
        allowed = true;
        store(token);
        return { ok: true };
      } catch {
        return signal?.aborted ? { ok: false, cancelled: true } : { ok: false, error: "Cannot reach mping. Check the connection and try again." };
      }
    },
    addHost: (host) => request("POST", "api/v1/targets", { host }),
    deleteTarget: (id) => request("DELETE", `api/v1/targets/${id}`),
    reset: () => request("POST", "api/v1/reset"),
    stop: () => request("POST", "api/v1/stop"),
    restart: () => request("POST", "api/v1/restart"),
    async downloadReport(format, filename, { signal } = {}) {
      try {
        const response = await fetch(`api/v1/report?format=${format}`, { headers: authHeaders(token), signal });
        if (!response.ok) {
          return parseErrorResponse(response);
        }
        const blob = await response.blob();
        if (signal?.aborted) return { ok: false, cancelled: true };
        const url = URL.createObjectURL(blob);
        const link = el("a", { attrs: { href: url, download: filename } });
        document.body.append(link);
        link.click();
        link.remove();
        setTimeout(() => URL.revokeObjectURL(url), 1000);
        return { ok: true };
      } catch (err) {
        if (signal?.aborted) return { ok: false, cancelled: true };
        return { ok: false, error: `Couldn't download report: ${err.message}` };
      }
    },
  };
}
