import { act, cleanup, render } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import markDark from "./brand/archivum-mark-dark.svg";
import markLight from "./brand/archivum-mark-light.svg";
import smallDark from "./brand/archivum-mark-small-dark.svg";
import smallLight from "./brand/archivum-mark-small-light.svg";
import { ProductMark } from "./ProductMark";
import { setTheme } from "./theme";

afterEach(() => {
  cleanup();
  localStorage.clear();
  document.documentElement.className = "";
});

describe("ProductMark", () => {
  it("shows the flat archivum mark of the app's theme, from 48 px", () => {
    act(() => setTheme("light"));
    const { container } = render(<ProductMark className="extra" size={48} />);
    const img = () => container.querySelector("img")!;
    expect(img().getAttribute("src")).toBe(markLight);
    expect(img().getAttribute("alt")).toBe("");
    expect(img().className).toBe("app-mark extra");
    expect(img().getAttribute("width")).toBe("48");
    expect(img().getAttribute("height")).toBe("48");

    act(() => setTheme("dark"));
    expect(img().getAttribute("src")).toBe(markDark);
    act(() => setTheme("light"));
    expect(img().getAttribute("src")).toBe(markLight);
  });

  it("shows the small variant of the app's theme in the header, without a size", () => {
    act(() => setTheme("dark"));
    const { container } = render(<ProductMark className="app-header__logo" small />);
    const img = () => container.querySelector("img")!;
    expect(img().getAttribute("src")).toBe(smallDark);
    expect(img().getAttribute("alt")).toBe("");
    expect(img().className).toBe("app-mark app-header__logo");
    expect(img().hasAttribute("width")).toBe(false);

    act(() => setTheme("light"));
    expect(img().getAttribute("src")).toBe(smallLight);
  });

  it("uses four different files", () => {
    expect(new Set([markLight, markDark, smallLight, smallDark]).size).toBe(4);
  });
});
