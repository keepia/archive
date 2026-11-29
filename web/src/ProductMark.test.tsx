import { act, cleanup, render } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import mark from "./brand/keepia-mark.svg";
import { ProductMark } from "./ProductMark";
import { setTheme } from "./theme";

afterEach(() => {
  cleanup();
  localStorage.clear();
  document.documentElement.className = "";
});

describe("ProductMark", () => {
  it("shows the keepia mark in both themes", () => {
    const { container } = render(<ProductMark className="extra" size={48} />);
    const img = () => container.querySelector("img")!;
    expect(img().getAttribute("src")).toBe(mark);
    expect(img().getAttribute("alt")).toBe("");
    expect(img().className).toBe("app-mark extra");
    expect(img().getAttribute("width")).toBe("48");
    expect(img().getAttribute("height")).toBe("48");

    act(() => setTheme("dark"));
    expect(img().getAttribute("src")).toBe(mark);
    act(() => setTheme("light"));
    expect(img().getAttribute("src")).toBe(mark);
  });

  it("shows the same file without a size, as in the header", () => {
    const { container } = render(<ProductMark className="app-header__logo" />);
    const img = () => container.querySelector("img")!;
    expect(img().getAttribute("src")).toBe(mark);
    expect(img().getAttribute("alt")).toBe("");
    expect(img().className).toBe("app-mark app-header__logo");
    expect(img().hasAttribute("width")).toBe(false);

    act(() => setTheme("dark"));
    expect(img().getAttribute("src")).toBe(mark);
  });
});
