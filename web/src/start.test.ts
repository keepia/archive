import { afterEach, describe, expect, it, vi } from "vitest";
import { showStartFailure, start } from "./start";

afterEach(() => {
  document.body.replaceChildren();
});

describe("start", () => {
  it("applies the language, then renders once, after the load resolved", async () => {
    const order: string[] = [];
    let loaded!: () => void;
    const load = () => new Promise<void>((r) => (loaded = r)).then(() => void order.push("loaded"));
    const onFail = vi.fn();
    const rendered = new Promise<void>((done) => {
      start({
        load,
        apply: () => order.push("apply"),
        render: () => {
          order.push("render");
          done();
        },
        onFail,
      });
    });
    // Nothing renders while the language loads.
    expect(order).toEqual([]);
    loaded();
    await rendered;
    expect(order).toEqual(["loaded", "apply", "render"]);
    expect(onFail).not.toHaveBeenCalled();
  });

  it("shows the failure and renders nothing when the load is rejected", async () => {
    const error = new Error("chunk gone");
    const apply = vi.fn();
    const render = vi.fn();
    const failed = await new Promise((onFail) => start({ load: () => Promise.reject(error), apply, render, onFail }));
    expect(failed).toBe(error);
    expect(apply).not.toHaveBeenCalled();
    expect(render).not.toHaveBeenCalled();
  });
});

describe("showStartFailure", () => {
  it("shows the message in both languages and a button that reloads, without the app", () => {
    const root = document.createElement("div");
    root.innerHTML = "<p>old content</p>";
    document.body.append(root);
    const reload = vi.fn();
    showStartFailure(root, reload);

    expect(root.textContent).not.toContain("old content");
    expect(root.querySelector('[role="alert"]')).not.toBeNull();
    expect(root.querySelector('p[lang="en"]')?.textContent).toBe("The page could not be loaded.");
    expect(root.querySelector('p[lang="de"]')?.textContent).toBe("Die Seite konnte nicht geladen werden.");
    const buttons = root.querySelectorAll("button");
    expect(buttons).toHaveLength(1);
    expect(reload).not.toHaveBeenCalled();
    buttons[0]!.click();
    expect(reload).toHaveBeenCalledTimes(1);
  });
});
