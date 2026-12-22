// readOnceMore (pklnx/archivum#220): a read the browser cancelled, a
// TypeError, runs once more; anything else is rethrown at once.
import { describe, expect, it, vi } from "vitest";
import { ApiError } from "./api";
import { readOnceMore } from "./retryRead";

/** A read that throws these errors in turn, then returns "page". */
function reads(...errors: Error[]) {
  return vi.fn(async () => {
    const e = errors.shift();
    if (e) throw e;
    return "page";
  });
}

describe("readOnceMore", () => {
  it("returns the value of the second call after a TypeError", async () => {
    const get = reads(new TypeError("Failed to fetch"));
    await expect(readOnceMore(get)).resolves.toBe("page");
    expect(get).toHaveBeenCalledTimes(2);
  });

  it("rethrows the second TypeError, after two calls", async () => {
    const second = new TypeError("Failed to fetch");
    const get = reads(new TypeError("Failed to fetch"), second, new TypeError("Failed to fetch"));
    await expect(readOnceMore(get)).rejects.toBe(second);
    expect(get).toHaveBeenCalledTimes(2);
  });

  it.each([
    ["an AbortError", new DOMException("aborted", "AbortError")],
    ["an ApiError", new ApiError(500, "boom")],
    ["a SyntaxError", new SyntaxError("Unexpected token")],
  ])("rethrows %s after one call", async (_, error) => {
    const get = reads(error as Error);
    await expect(readOnceMore(get)).rejects.toBe(error);
    expect(get).toHaveBeenCalledTimes(1);
  });

  it("rethrows a TypeError after one call when the signal was aborted", async () => {
    const ctl = new AbortController();
    const error = new TypeError("Failed to fetch");
    const get = vi.fn(async () => {
      ctl.abort();
      throw error;
    });
    await expect(readOnceMore(get, ctl.signal)).rejects.toBe(error);
    expect(get).toHaveBeenCalledTimes(1);
  });

  it("goes by the type, not the words: Safari's Load failed runs once more", async () => {
    const get = reads(new TypeError("Load failed"));
    await expect(readOnceMore(get, new AbortController().signal)).resolves.toBe("page");
    expect(get).toHaveBeenCalledTimes(2);
  });
});
