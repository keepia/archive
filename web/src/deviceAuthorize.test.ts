import { afterEach, describe, expect, it, vi } from "vitest";
import { authorizePath, endDeviceSignIn, pendingDeviceSignIn, readDeviceRequest, signInPage } from "./deviceAuthorize";

// The start of a device sign-in (#184, part 3): the request leaves the
// address bar before anything else sees it, and waits in memory.

const query =
  "?client_id=archivum-mac&redirect_uri=http%3A%2F%2F127.0.0.1%3A18190%2Fcallback&code_challenge=abc&code_challenge_method=S256" +
  "&scope=read+sync&state=x%26code%3Dy%23z%2B%3D&device_name=Pat%E2%80%99s+Mac";

const read = (pathname: string, search: string) => {
  const replaceState = vi.fn();
  readDeviceRequest({ pathname, search }, { replaceState });
  return replaceState;
};

afterEach(endDeviceSignIn);

describe("readDeviceRequest", () => {
  it("takes the request from the address and replaces the history entry with the confirm view", () => {
    const replaceState = read(authorizePath, query);
    expect(replaceState).toHaveBeenCalledTimes(1);
    expect(replaceState).toHaveBeenCalledWith(null, "", signInPage);
    expect(signInPage).toBe("/?view=device-sign-in");
    expect(pendingDeviceSignIn()).toEqual({
      client_id: "archivum-mac",
      redirect_uri: "http://127.0.0.1:18190/callback",
      code_challenge: "abc",
      code_challenge_method: "S256",
      scope: "read sync",
      state: "x&code=y#z+=",
      device_name: "Pat’s Mac",
    });
    // Reading it does not use it up; only the end does.
    expect(pendingDeviceSignIn()).not.toBeNull();
    endDeviceSignIn();
    expect(pendingDeviceSignIn()).toBeNull();
  });

  it("does nothing on any other path", () => {
    for (const path of ["/", "/device/authorize/", "/device", "/oauth/callback"]) {
      const replaceState = read(path, query);
      expect(replaceState, path).not.toHaveBeenCalled();
      expect(pendingDeviceSignIn(), path).toBeNull();
    }
  });

  it("cleans the address but keeps no request when none of its parameters is there", () => {
    const replaceState = read(authorizePath, "?foo=bar");
    expect(replaceState).toHaveBeenCalledWith(null, "", signInPage);
    expect(pendingDeviceSignIn()).toBeNull();
  });

  it("sends a parameter given twice empty, so the server refuses it, and a missing one empty", () => {
    read(authorizePath, `${query}&state=other&redirect_uri=http%3A%2F%2Fevil.example%2Fcallback`);
    const r = pendingDeviceSignIn()!;
    expect(r.state).toBe("");
    expect(r.redirect_uri).toBe("");
    expect(r.client_id).toBe("archivum-mac");
    read(authorizePath, "?client_id=archivum-mac");
    expect(pendingDeviceSignIn()).toEqual({
      client_id: "archivum-mac", redirect_uri: "", code_challenge: "", code_challenge_method: "", scope: "", state: "", device_name: "",
    });
  });
});
