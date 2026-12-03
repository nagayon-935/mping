// Shared visibility-gated periodic polling and standard event-load messages.

export const SESSION_ENDED_MSG = "Session ended — events are not available.";

export function loadErrorMsg(err) {
  return `Couldn't load events: ${err.message}`;
}

/**
 * Polls `load()` on an interval and on `visibilitychange` while active and
 * the document is visible, serializing in-flight requests (`pending`).
 *
 * @param {{
 *   intervalMs: number,
 *   isActive?: () => boolean,
 *   isStopped?: () => boolean,
 *   onStopped?: () => void,
 *   load: () => Promise<void>,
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
    try {
      await opts.load();
    } catch (err) {
      opts.onError?.(err);
    } finally {
      pending = false;
      opts.onFinally?.();
    }
  };

  setInterval(refresh, opts.intervalMs);
  document.addEventListener("visibilitychange", refresh);
  return refresh;
}
