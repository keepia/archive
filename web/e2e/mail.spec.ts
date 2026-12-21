import { expect, test } from "./fixtures";

test("search, open a message, switch text and HTML, go back with u", async ({ page }) => {
  // Inline images are embedded in the HTML: the frame requests no part.
  const partRequests: string[] = [];
  page.on("request", (r) => {
    if (/\/api\/messages\/[^/]+\/parts\//.test(new URL(r.url()).pathname)) partRequests.push(r.url());
  });
  await page.goto("/");
  const list = page.getByRole("list", { name: "Messages" });
  await expect(list.getByRole("button").first()).toBeVisible();

  await page.getByRole("searchbox", { name: "Search mail" }).fill("weekend");
  const hit = list.getByRole("button", { name: /Photos from the weekend and the lease/ });
  await expect(hit).toBeVisible();
  // Only the one message has the word.
  await expect(list.getByRole("button")).toHaveCount(1);
  await expect(page).toHaveURL(/[?&]q=weekend/);
  await list.getByRole("button").first().click();

  const message = page.getByRole("article");
  await expect(message.getByRole("heading", { level: 1 })).toHaveText("Photos from the weekend and the lease");
  await expect(message.getByRole("definition").first()).toHaveText("Sam Taylor <sam@example.org>");
  // Where it was found is behind Details (#203).
  await expect(message.getByText("personal / INBOX")).toBeHidden();
  await message.getByRole("button", { name: "Details" }).click();
  await expect(message.getByText("personal / INBOX")).toBeVisible();
  const attachments = message.getByRole("list", { name: "Attachments" });
  await expect(attachments.getByRole("link", { name: /Lease\.pdf/ })).toBeVisible();
  await expect(attachments.getByRole("link", { name: /Weekend\.png/ })).toBeVisible();

  // The HTML part shows first, in the sandboxed frame.
  const frame = message.getByTitle("Message content").contentFrame();
  await expect(frame.getByRole("heading", { name: "Hi Alex," })).toBeVisible();
  // The cid: logo shows (a data: URL, 16 pixels wide); the tracking pixel
  // stays blocked.
  const logo = frame.locator('img[src^="data:image/png;base64,"]');
  await expect(logo).toHaveCount(1);
  await expect.poll(() => logo.evaluate((img: HTMLImageElement) => img.complete && img.naturalWidth)).toBe(16);
  await expect.poll(() => frame.locator('img[src^="https://tracker.example/"]').evaluate((img: HTMLImageElement) => img.naturalWidth)).toBe(0);

  await message.getByRole("button", { name: "Show text" }).click();
  await expect(message.getByTitle("Message content")).toHaveCount(0);
  await expect(message.getByText(/I attached the signed lease as well/)).toBeVisible();

  await message.getByRole("button", { name: "Show HTML" }).click();
  await expect(message.getByTitle("Message content").contentFrame().getByRole("heading", { name: "Hi Alex," })).toBeVisible();

  // u removes the reading pane: the focus returns to the row (#311).
  await page.keyboard.press("u");
  await expect(page.getByRole("article")).toHaveCount(0);
  await expect(page).not.toHaveURL(/[?&]m=/);
  await expect(hit).toBeFocused();
  // The search stays.
  await expect(page.getByRole("searchbox", { name: "Search mail" })).toHaveValue("weekend");
  await expect(hit).toBeVisible();
  expect(partRequests).toEqual([]);
});

test("a word only in a PDF finds the message, and the row names the attachment (#390)", async ({ page }) => {
  await page.goto("/");
  const list = page.getByRole("list", { name: "Messages" });
  await expect(list.getByRole("button").first()).toBeVisible();

  // "deposit" is only in the text of Lease.pdf, not in the message itself.
  await page.getByRole("searchbox", { name: "Search mail" }).fill("deposit");
  await expect(page).toHaveURL(/[?&]q=deposit/);
  // The file name on its own line (#479), then the snippet from the PDF with
  // the match marked: only a search result has it, the full list shows the
  // start of the body.
  const hit = list.getByRole("button", { name: /Photos from the weekend and the lease/ });
  await expect(hit.locator(".mail-row__match-line")).toHaveText("In Lease.pdf:");
  const snippet = hit.locator(".mail-row__snippet");
  await expect(snippet).toContainText(/security deposit/);
  await expect(snippet.locator("mark")).toHaveText(["deposit"]);
  // Only the one message has the word.
  await expect(list.getByRole("button")).toHaveCount(1);
});

test("a word only in a scanned PDF finds the message (#23)", async ({ page }) => {
  await page.goto("/");
  const list = page.getByRole("list", { name: "Messages" });
  await expect(list.getByRole("button").first()).toBeVisible();

  // "Lakeside" is only in the scan Receipts 2025.pdf, which has no text
  // layer: the demo recognised it (OCR) before it started.
  await page.getByRole("searchbox", { name: "Search mail" }).fill("lakeside");
  await expect(page).toHaveURL(/[?&]q=lakeside/);
  const hit = list.getByRole("button", { name: /Documents for the tax return/ });
  await expect(hit.locator(".mail-row__match-line")).toHaveText("In Receipts 2025.pdf:");
  await expect(hit.locator(".mail-row__snippet mark")).toHaveText(["Lakeside"]);
  await expect(list.getByRole("button")).toHaveCount(1);
});

test("only in archive, and search all mail from an account", async ({ page }) => {
  await page.goto("/");
  // Only in archive is a section of the shell's SideNav (a rail here); the
  // accounts and folders are the mail view's tree.
  const nav = page.getByRole("navigation", { name: "Main navigation" });
  const tree = page.getByRole("tree", { name: "Accounts and folders" });
  const list = page.getByRole("list", { name: "Messages" });

  // In All mail too, the row's own flag tags the message that is only in the
  // archive, and no other row (#310).
  const invoice = list.getByRole("button", { name: /Your 2026 premium invoice/ });
  await expect(invoice).toContainText("Only in archive");
  await expect(list.getByRole("button").filter({ hasText: "Only in archive" })).toHaveCount(1);

  await nav.getByRole("link", { name: /^Only in archive \d+$/ }).click();
  await expect(page).toHaveURL(/[?&]gone=1/);
  const gone = list.getByRole("button", { name: /Your 2026 premium invoice/ });
  await expect(gone).toBeVisible();
  await expect(list.getByRole("button")).toHaveCount(1);
  await gone.click();
  // The location tag is a toggletip button, behind Details (#203). A click,
  // Enter and Space open its hint; Escape closes it (#310).
  await page.getByRole("article").getByRole("button", { name: "Details" }).click();
  const where = page.getByRole("article").getByRole("button", { name: /no longer on the server/ });
  const hint = page.getByText("The server no longer lists this message here. The archive keeps it.");
  await expect(where).toBeVisible();
  await expect(hint).toBeHidden();
  await where.click();
  await expect(hint).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(hint).toBeHidden();
  await expect(where).toBeFocused();
  // The message stays open: Escape went to the toggletip.
  await expect(page.getByRole("article")).toBeVisible();
  for (const key of ["Enter", "Space"]) {
    await where.press(key);
    await expect(hint, key).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(hint, key).toBeHidden();
  }

  // In the work account the word is not found; "Search all mail" finds it.
  await page.goto("/");
  await tree.getByRole("treeitem", { name: "work", exact: true }).click();
  await expect(page).toHaveURL(/[?&]account=work/);
  await page.getByRole("searchbox", { name: "Search mail" }).fill("premium");
  // In the list: the list's hidden status reads the same text (#311).
  await expect(list.getByText("No messages match your search.")).toBeVisible();
  await page.getByRole("button", { name: "Search all mail" }).click();
  await expect(page).not.toHaveURL(/[?&]account=/);
  await expect(list.getByRole("button", { name: /Your 2026 premium invoice/ })).toBeVisible();
  await expect(page.getByRole("searchbox", { name: "Search mail" })).toHaveValue("premium");
});
