// Escape after a mouse click (keepia/archive#133). In Safari on macOS a click
// does not focus a button: the focus goes to the nearest focusable ancestor
// or the body, so Carbon's own Escape handlers (a popover's, from inside its
// content; a toggletip's, from its button) never see the key. These tests run
// the popovers and the toggletip under the click models (clickModel.ts) in
// every engine; in macOS WebKit the models are redundant but harmless.
import type { Page } from "@playwright/test";
import { expect, test } from "./fixtures";
import { focusOnBody, useClickModel } from "./clickModel";

test.describe("search filters", () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  test("Escape closes the popover after a click on the button and after a click inside it", async ({ page }) => {
    await useClickModel(page);
    await page.goto("/");
    await expect(page.getByRole("list", { name: "Messages" }).getByRole("button").first()).toBeVisible();
    const button = page.getByRole("button", { name: "Filters", exact: true });
    const form = page.getByRole("group", { name: "Filters", exact: true });

    await button.click();
    await expect(form).toBeVisible();
    expect(await focusOnBody(page)).toBe(true);
    await page.keyboard.press("Escape");
    await expect(form).toHaveCount(0);
    await expect(button).toHaveAttribute("aria-expanded", "false");
    await expect(button).toBeFocused();

    // A click on a preset takes the focus off the popover again; Escape still closes it.
    await button.click();
    await expect(form).toBeVisible();
    // Pressed by hand: after the click the engine may focus the control (Chromium does), but the mousedown leaves the focus on the body.
    await form.getByText("Last 30 days", { exact: true }).hover();
    await page.mouse.down();
    expect(await focusOnBody(page)).toBe(true);
    await page.mouse.up();
    await expect(form.getByRole("radio", { name: "Last 30 days" })).toBeChecked();
    await page.keyboard.press("Escape");
    await expect(form).toHaveCount(0);
    await expect(button).toHaveAttribute("aria-expanded", "false");
    await expect(button).toBeFocused();
  });
});

// The Holds tab's filter: a labelled button on a desktop, the icon-only one on a narrow screen.
for (const size of [
  { name: "desktop 1280×800", viewport: { width: 1280, height: 800 } },
  { name: "narrow 320×640", viewport: { width: 320, height: 640 } },
]) {
  test.describe(`holds filter, ${size.name}`, () => {
    test.use({ viewport: size.viewport });

    test("Escape closes the popover after a click on the button, and after a press on its checkbox", async ({ page }) => {
      await useClickModel(page);
      await page.goto("/?view=retention&tab=holds");
      const holds = page.getByRole("main").getByRole("tabpanel");
      const filter = holds.getByRole("button", { name: "Filters", exact: true });
      await expect(filter).toHaveAttribute("aria-expanded", "false");
      await filter.click();
      await expect(filter).toHaveAttribute("aria-expanded", "true");
      expect(await focusOnBody(page)).toBe(true);
      const showReleased = page.getByRole("checkbox", { name: "Show released holds" });
      await expect(showReleased).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(filter).toHaveAttribute("aria-expanded", "false");
      await expect(showReleased).toHaveCount(0);
      await expect(filter).toBeFocused();

      // Again, with a press on the checkbox's label between.
      await filter.click();
      await expect(showReleased).toBeVisible();
      // Carbon draws the box on the label, over the input: a person clicks that. Pressed by hand, as above.
      await page.locator(`label[for="${await showReleased.getAttribute("id")}"]`).hover();
      await page.mouse.down();
      expect(await focusOnBody(page)).toBe(true);
      await page.mouse.up();
      await expect(showReleased).toBeChecked();
      await page.keyboard.press("Escape");
      await expect(filter).toHaveAttribute("aria-expanded", "false");
      await expect(showReleased).toHaveCount(0);
      await expect(filter).toBeFocused();
      // The filter stays set: Escape closes the popover, it does not undo the choice.
      await expect(filter).toHaveClass(/\bretention-toolbar__filter--set\b/);
    });
  });
}

/** The URL of the archived message whose location is gone from the server, opened without any click model. */
async function goneMessage(page: Page): Promise<string> {
  await page.goto("/?gone=1");
  const row = page.getByRole("list", { name: "Messages" }).getByRole("button", { name: /Your 2026 premium invoice/ });
  await row.click();
  await expect(page).toHaveURL(/[?&]m=/);
  return page.url();
}

// The location toggletip behind Details. Under the ancestor model a click
// also moves the focus to the reading pane's region, as Safari does, which is
// what closes a toggletip whose button had the focus (Carbon closes it on a
// blur to somewhere else): the second click must still close it.
for (const model of [
  { name: "focus on the body", options: {} },
  { name: "focus to the nearest focusable ancestor", options: { focusAncestor: true } },
]) {
  test.describe(`location toggletip, click model: ${model.name}`, () => {
    test.use({ viewport: { width: 1280, height: 800 } });

    test("Escape after a click closes the hint and returns the focus; a second click closes it", async ({ page }) => {
      // By URL, so that the setup's clicks stay out of the model.
      const url = await goneMessage(page);
      await useClickModel(page, model.options);
      await page.goto(url);
      const article = page.getByRole("article");
      await article.getByRole("button", { name: "Details" }).click();
      const where = article.getByRole("button", { name: /no longer on the server/ });
      const hint = page.getByText("The server no longer lists this message here. The archive keeps it.");
      await expect(where).toBeVisible();
      await expect(hint).toBeHidden();

      await where.click();
      await expect(hint).toBeVisible();
      await page.keyboard.press("Escape");
      await expect(hint).toBeHidden();
      await expect(where).toBeFocused();
      // The message stays open: the Escape went to the toggletip.
      await expect(article).toBeVisible();

      // Open and close by clicks on the trigger.
      await where.click();
      await expect(hint).toBeVisible();
      await where.click();
      await expect(hint).toBeHidden();
    });
  });
}
