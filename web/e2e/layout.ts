// Layout checks shared by the settings pages' phone tests (#369, #370).
import type { Locator, Page } from "@playwright/test";
import { expect } from "./fixtures";

/** Whether the page scrolls sideways. */
export const sideScrolls = (page: Page) => page.evaluate(() => document.documentElement.scrollWidth > document.documentElement.clientWidth);

type Rect = { top: number; bottom: number; left: number; right: number };
const rect = (el: Locator) =>
  el.evaluate((e): Rect => {
    const r = e.getBoundingClientRect();
    return { top: r.top, bottom: r.bottom, left: r.left, right: r.right };
  });

/**
 * A detail page's header: the overflow menu (⋮) stays at the end of the
 * actions row, on the line of the last button, and nothing leaves the
 * window (#369). `menuName` is the menu's accessible name.
 */
export async function menuAtRowEnd(page: Page, main: Locator, menuName: RegExp) {
  const actions = main.locator(".page-header__actions");
  const buttons = actions.getByRole("button");
  const menu = actions.getByRole("button", { name: menuName });
  await expect(menu).toHaveCount(1);
  const count = await buttons.count();
  expect(count, "the header has buttons besides the menu").toBeGreaterThan(1);
  // The menu is the last button; the one before it is the last action.
  await expect(buttons.last()).toHaveAccessibleName(menuName);
  const last = await rect(buttons.nth(count - 2));
  const m = await rect(menu);
  const row = await rect(actions);
  const where = `menu ${JSON.stringify(m)}, last button ${JSON.stringify(last)}, actions ${JSON.stringify(row)}`;
  expect(m.top < last.bottom && last.top < m.bottom, `the menu is on the last button's line: ${where}`).toBe(true);
  expect(m.left, `the menu is right of the last button: ${where}`).toBeGreaterThanOrEqual(last.right);
  expect(Math.abs(m.right - row.right), `the menu ends the actions row: ${where}`).toBeLessThanOrEqual(1);
  for (const b of await buttons.all()) await expect(b).toBeInViewport({ ratio: 1 });
  expect(await sideScrolls(page), "the page scrolls sideways").toBe(false);
}

/**
 * The Legal holds toolbar (#370, #375): everything drawn in it lies inside
 * the toolbar's box, which paints its background; the filter button and Add
 * hold do not overlap; the toolbar keeps Carbon's 48 px and the table starts
 * below it. The first check is generic on purpose: it covers whatever the
 * toolbar holds, so it caught the old toggle's switch below the bar.
 * It runs with the filter closed and neither hover nor focus on its button,
 * whose tooltip draws below the toolbar while shown.
 * The filter button shows its name next to the icon (labeled, #122), or is
 * Carbon's square icon-only button on a narrow screen.
 */
export async function holdsToolbarFits(
  page: Page,
  panel: Locator,
  names: { add: string; filter: string },
  { labeled }: { labeled: boolean },
) {
  const toolbar = panel.locator(".cds--table-toolbar");
  const add = panel.getByRole("button", { name: names.add, exact: true });
  const filter = panel.getByRole("button", { name: names.filter, exact: true });
  // The holds table, or the empty list's text when no hold is active.
  const body = panel.locator(".retention-table table:not(.cds--skeleton), .retention-table__empty").first();
  await expect(body).toBeVisible();
  await expect(filter).toHaveCount(1);
  await expect(filter).toHaveAttribute("aria-expanded", "false");
  await expect(add).toBeVisible();
  await page.mouse.move(0, 0);
  await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
  await expect(panel.locator(".cds--table-toolbar .cds--popover--open")).toHaveCount(0);
  const box = await rect(toolbar);
  // 1. Every rendered part: a box larger than 1 × 1 px (visually hidden text
  // is 1 px) that the browser draws.
  const outside = await toolbar.evaluate((bar) => {
    const b = bar.getBoundingClientRect();
    const out: string[] = [];
    for (const el of bar.querySelectorAll("*")) {
      const r = el.getBoundingClientRect();
      if (r.width <= 1 || r.height <= 1) continue;
      if (!el.checkVisibility({ opacityProperty: true, visibilityProperty: true })) continue;
      if (r.top >= b.top - 0.5 && r.bottom <= b.bottom + 0.5 && r.left >= b.left - 0.5 && r.right <= b.right + 0.5) continue;
      const name = `${el.tagName.toLowerCase()}.${String(el.getAttribute("class") ?? "").trim().replace(/\s+/g, ".")}`;
      out.push(`${name} ${JSON.stringify({ top: r.top, bottom: r.bottom, left: r.left, right: r.right })}`);
    }
    return out;
  });
  expect(outside, `parts outside the toolbar ${JSON.stringify(box)}`).toEqual([]);
  // 2. The two controls, inside and apart.
  for (const [name, el] of [
    [names.filter, filter],
    [names.add, add],
  ] as const) {
    const r = await rect(el);
    const where = `${name} ${JSON.stringify(r)}, toolbar ${JSON.stringify(box)}`;
    expect(
      r.top >= box.top - 0.5 && r.bottom <= box.bottom + 0.5 && r.left >= box.left - 0.5 && r.right <= box.right + 0.5,
      `${name} inside the toolbar: ${where}`,
    ).toBe(true);
  }
  const f = await rect(filter);
  const a = await rect(add);
  await expect(filter.locator("svg")).toBeVisible();
  if (labeled) {
    // The name is drawn: its text is rendered (innerText skips hidden text),
    // and a text node holding it has a real box inside the button, and so
    // has its parent (a 1 px visually hidden span passes neither).
    await expect(filter).toContainText(names.filter, { useInnerText: true });
    const drawn = await filter.evaluate((button, name) => {
      const b = button.getBoundingClientRect();
      const walker = document.createTreeWalker(button, NodeFilter.SHOW_TEXT);
      for (let n = walker.nextNode(); n; n = walker.nextNode()) {
        if (!n.textContent?.includes(name)) continue;
        const range = document.createRange();
        range.selectNodeContents(n);
        const r = range.getBoundingClientRect();
        const p = (n.parentElement as HTMLElement).getBoundingClientRect();
        if (r.width < 8 || r.height < 8 || p.width < 8 || p.height < 8) continue;
        if (r.left >= b.left - 0.5 && r.right <= b.right + 0.5 && r.top >= b.top - 0.5 && r.bottom <= b.bottom + 0.5) return true;
      }
      return false;
    }, names.filter);
    expect(drawn, `${names.filter} is drawn as text inside its button ${JSON.stringify(f)}`).toBe(true);
  } else {
    // Carbon's icon-only button: the name is its tooltip; square, 48 px.
    expect(Math.abs(f.right - f.left - (f.bottom - f.top)), `icon-only filter button is square ${JSON.stringify(f)}`).toBeLessThanOrEqual(2);
    expect(Math.abs(f.bottom - f.top - 48), `icon-only filter button is 48 px high ${JSON.stringify(f)}`).toBeLessThanOrEqual(0.5);
  }
  const apart = f.bottom <= a.top || a.bottom <= f.top || f.right <= a.left || a.right <= f.left;
  expect(apart, `${names.filter} ${JSON.stringify(f)} and ${names.add} ${JSON.stringify(a)} overlap`).toBe(true);
  // 3. Carbon's 48 px.
  expect(Math.abs(box.bottom - box.top - 48), `toolbar height ${box.bottom - box.top}`).toBeLessThanOrEqual(0.5);
  // 4. The table below, no sideways scroll.
  const below = await rect(body);
  expect(below.top, "the table starts below the toolbar").toBeGreaterThanOrEqual(box.bottom - 0.5);
  expect(await sideScrolls(page), "the page scrolls sideways").toBe(false);
}

/**
 * The vertical centres in each body row of a table: of every visible cell's
 * first text line (a Range over its first visible text node) and of the row
 * menu's icon (⋮), by cell. Cells with nothing visible to read are left out.
 */
export const rowCentres = (table: Locator) =>
  table.evaluate((t) =>
    [...t.querySelectorAll("tbody tr")].map((tr) => {
      const centres: { cell: string; centre: number }[] = [];
      for (const [i, cell] of [...tr.children].entries()) {
        if (!(cell as HTMLElement).checkVisibility()) continue;
        const icon = cell.querySelector(".cds--overflow-menu svg");
        let box: DOMRect | null = icon ? icon.getBoundingClientRect() : null;
        if (!box) {
          const walk = document.createTreeWalker(cell, NodeFilter.SHOW_TEXT);
          for (let n = walk.nextNode(); n && !box; n = walk.nextNode()) {
            const parent = n.parentElement;
            if (!n.textContent?.trim() || !parent?.checkVisibility() || parent.closest(".cds--visually-hidden, .cds--popover-content")) continue;
            const range = document.createRange();
            range.selectNodeContents(n);
            // The first line box of the text: a wrapped text has one per line.
            const first = range.getClientRects()[0];
            if (first && first.height > 0) box = first;
          }
        }
        if (box) centres.push({ cell: icon ? `${i}: ⋮` : `${i}: ${(cell.textContent ?? "").trim().slice(0, 24)}`, centre: box.top + box.height / 2 });
      }
      return centres;
    }),
  );

/**
 * Every row of a table holds its cells on one top alignment: each cell's
 * first line and the ⋮ sit within 1.5 px of the row header's first line
 * (#378), 2 px in WebKit. `menus` is how many rows at least have a ⋮ that is
 * checked.
 */
export async function rowsAligned(table: Locator, menus = 1) {
  // Engine fact (#398, first WebKit run): WebKit's line boxes put a cell
  // 1.99 px off the row header where Chromium's are within 1.5 px (sub-pixel
  // layout and font metrics); a coordinator decision allows 2 px there.
  const tolerance = table.page().context().browser()?.browserType().name() === "webkit" ? 2 : 1.5;
  await expect(table.locator("tbody tr").first()).toBeVisible();
  const all = await rowCentres(table);
  expect(all.filter((cells) => cells.some((c) => c.cell.endsWith("⋮"))).length, `rows with a ⋮ in ${JSON.stringify(all)}`).toBeGreaterThanOrEqual(menus);
  for (const cells of all) {
    expect(cells.length, `cells of ${JSON.stringify(cells)}`).toBeGreaterThan(1);
    const name = cells[0]!.centre;
    for (const c of cells) expect(Math.abs(c.centre - name), `${c.cell} against the row header in ${JSON.stringify(cells)}`).toBeLessThanOrEqual(tolerance);
  }
}

// Tooltips in scroll containers (#379).

/** A scroll container's sideways scroll state and box. */
export const sideScroll = (container: Locator) =>
  container.evaluate((e) => {
    const r = e.getBoundingClientRect();
    const box: Rect = { top: r.top, bottom: r.bottom, left: r.left, right: r.right };
    return { scrollLeft: e.scrollLeft, scrollWidth: e.scrollWidth, clientWidth: e.clientWidth, box };
  });

/**
 * An open tooltip (or toggletip) neither widens nor scrolls its scroll
 * container sideways, and its bubble lies inside the container's box
 * (±0.5px) and, with `viewport`, inside the window.
 */
export async function tooltipInside(page: Page, container: Locator, tip: Locator, name: string, opts: { viewport?: boolean } = {}) {
  await expect(tip).toBeVisible();
  const c = await sideScroll(container);
  // Carbon puts role="tooltip" on the popover's anchor box; the bubble is
  // its .cds--popover-content.
  const t = await tip.evaluate((e): Rect => {
    const r = (e.matches(".cds--popover-content") ? e : (e.querySelector(".cds--popover-content") ?? e)).getBoundingClientRect();
    return { top: r.top, bottom: r.bottom, left: r.left, right: r.right };
  });
  const where = `${name}: tooltip ${JSON.stringify(t)}, container ${JSON.stringify(c)}`;
  expect(c.scrollLeft, `the container is not scrolled sideways, ${where}`).toBe(0);
  expect(c.scrollWidth, `the container does not get wider, ${where}`).toBe(c.clientWidth);
  expect(t.left >= c.box.left - 0.5 && t.right <= c.box.right + 0.5, `the tooltip lies inside the container, ${where}`).toBe(true);
  if (opts.viewport) {
    const width = await page.evaluate(() => document.documentElement.clientWidth);
    expect(t.left >= -0.5 && t.right <= width + 0.5, `the tooltip lies inside the window (${width}px), ${where}`).toBe(true);
  }
}

// Actions columns of tables that can be wider than their box
// (pklnx/archivum#259, pklnx/archivum#272).

/**
 * The buttons in a table's last column, row menus and others, one cannot
 * reach without scrolling sideways: the button leaves the table's box or the
 * window, or something covers it. Rows are scrolled to vertically only:
 * scrollIntoViewIfNeeded on the button would scroll the box sideways too and
 * hide the fault.
 */
export const menusOutOfReach = (table: Locator) =>
  table.evaluate((t) => {
    const box = t.parentElement!;
    const buttons = [...t.querySelectorAll("tbody td:last-child button")];
    const rows = new Set(buttons.map((button) => button.closest("tr"))).size;
    if (rows < 2) return [`only ${rows} rows with a button`];
    return buttons.flatMap((button) => {
      button.closest("tr")!.firstElementChild!.scrollIntoView({ block: "center", inline: "nearest" });
      box.scrollLeft = 0;
      const b = button.getBoundingClientRect();
      const c = box.getBoundingClientRect();
      const label = button.getAttribute("aria-labelledby");
      const name = (label ? document.getElementById(label)?.textContent : button.getAttribute("aria-label")) ?? button.textContent;
      const cut = Math.max(c.left - b.left, b.right - c.right, -b.left, b.right - document.documentElement.clientWidth);
      if (cut > 0.5) return [`${name}: cut off by ${Math.round(cut)} px`];
      if (b.top < 0 || b.bottom > window.innerHeight) return [`${name}: above or below the window`];
      const top = document.elementFromPoint((b.left + b.right) / 2, (b.top + b.bottom) / 2);
      return button.contains(top) ? [] : [`${name}: covered by ${top?.tagName}`];
    });
  });

/** The background of a row's last cell, and the one its row shows next to it. */
export const menuCellColours = (row: Locator) =>
  row.evaluate((tr) => {
    const painted = (el: Element | null) => {
      for (; el; el = el.parentElement) {
        const colour = getComputedStyle(el).backgroundColor;
        if (colour !== "transparent" && colour !== "rgba(0, 0, 0, 0)") return colour;
      }
      return "none";
    };
    const cell = tr.lastElementChild!;
    return { cell: getComputedStyle(cell).backgroundColor, row: painted(cell.previousElementSibling) };
  });
