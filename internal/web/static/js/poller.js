// Shared visibility-gated periodic polling and standard event-load messages.

export const SESSION_ENDED_MSG = "Session ended — events are not available.";

export function loadErrorMsg(err) {
  return `Couldn't load events: ${err.message}`;
}

/** A load still pending after this long is aborted, so polling resumes. */
export const LOAD_TIMEOUT_MS = 10000;

/**
 * Polls `load(signal)` on an interval and on `visibilitychange` while active
 * and the document is visible, serializing in-flight requests (`pending`).
 * `signal` aborts after `timeoutMs` (default LOAD_TIMEOUT_MS): a load must
 * pass it to its fetches, or one hung response would stop polling for good.
 *
 * @param {{
 *   intervalMs: number,
 *   isActive?: () => boolean,
 *   isStopped?: () => boolean,
 *   onStopped?: () => void,
 *   load: (signal: AbortSignal) => Promise<void>,
 *   timeoutMs?: number,
 *   onError?: (err: Error) => void,
 *   onFinally?: () => void,
 * }} opts
 * @returns {() => Promise<void>} refresh function
 */
export function createVisibilityPoller(opts) {
  let pending = false;

  const refresh = async () => {
    if (opts.isActive && !opts.isActive()) return;
    if (pending || document.hidden) return;
    if (opts.isStopped?.()) {
      opts.onStopped?.();
      return;
    }
    pending = true;
    const abort = new AbortController();
    const timer = setTimeout(
      () => abort.abort(new Error("request timed out")),
      opts.timeoutMs ?? LOAD_TIMEOUT_MS,
    );
    try {
      await opts.load(abort.signal);
    } catch (err) {
      opts.onError?.(err);
    } finally {
      clearTimeout(timer);
      pending = false;
      opts.onFinally?.();
    }
  };

  setInterval(refresh, opts.intervalMs);
  document.addEventListener("visibilitychange", refresh);
  return refresh;
}
