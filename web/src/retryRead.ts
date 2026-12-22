/**
 * Runs a read once more when the browser cancelled it (pklnx/archivum#220).
 *
 * A request the browser cancels, not the page (one started inside the
 * keydown of an Escape that settles a date range, for one), rejects with a
 * `TypeError`; the page's own aborts reject with an `AbortError`, which is
 * none. The decision goes by type only: Chrome ("Failed to fetch"), Firefox
 * and Safari ("Load failed") word the message differently.
 *
 * `get` must be a read (a GET): it may reach the server twice. With
 * `signal` aborted before the second call the first error is rethrown.
 * Callers keep their own `signal.aborted` check after this.
 */
export async function readOnceMore<T>(get: () => Promise<T>, signal?: AbortSignal): Promise<T> {
  try {
    return await get();
  } catch (err) {
    if (!(err instanceof TypeError) || signal?.aborted) throw err;
    return get();
  }
}
