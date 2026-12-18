import { expect, test } from "./fixtures";

// Content encryption per account (keepia/archive#111, part 3c of #51): the
// demo's account "private" is encrypted (tools/demo, demoEncrypted). Its
// search finds word beginnings, not parts of words, and the mail view says
// so; its page shows the state, and switching off asks for the step-up and
// the account's name. Nothing here switches it: other tests search it.
//
// Counter-proofs, each run and seen failing:
// - the demo leaves "private" unencrypted (demoEncrypted not called in
//   tools/demo): the first test fails at the notice after "electr", the
//   second at the Encrypted tag;
// - the same with the notice shown in every scope (encryptedNotice always
//   true in App.tsx): "tricity" finds the bill through the subject's
//   substring match, and the first test fails at the empty state after
//   "tricity";
// - the notice alone shown in every scope: the first test fails at the
//   notice's count of 0 in "work";
// - Switch off enabled once the password is filled in, without the name
//   (primaryButtonDisabled={password === ""}): the second test fails at
//   toBeDisabled() before the name is typed.

test("search in an encrypted account finds word beginnings, not parts of words, and says so", async ({ page }) => {
  await page.goto("/?account=private");
  const list = page.getByRole("list", { name: "Messages" });
  await expect(list.getByRole("button")).toHaveCount(2);
  const notice = page.getByText(/^Encrypted accounts: search finds whole words and word beginnings/);
  // No notice without a text search.
  await expect(notice).toHaveCount(0);

  const search = page.getByRole("searchbox", { name: "Search mail" });
  await search.fill("electr");
  await expect(page).toHaveURL(/[?&]q=electr/);
  await expect(list.getByRole("button", { name: /Your quarterly electricity bill/ })).toBeVisible();
  await expect(list.getByRole("button")).toHaveCount(1);
  await expect(notice).toBeVisible();

  // A part of a word is not found in an encrypted account.
  await search.fill("tricity");
  await expect(page).toHaveURL(/[?&]q=tricity/);
  await expect(page.locator(".empty-state__title")).toHaveText("No messages match your search.");
  await expect(list.getByRole("button", { name: /Your quarterly electricity bill/ })).toHaveCount(0);
  await expect(notice).toBeVisible();

  // An account without encryption gets no notice, and there a part of a
  // word is found: "fsite" finds "Offsite planning".
  await page.goto("/?account=work&q=deals");
  await expect(list.getByRole("button").first()).toBeVisible();
  await expect(notice).toHaveCount(0);
  await search.fill("fsite");
  await expect(page).toHaveURL(/[?&]q=fsite/);
  await expect(list.getByRole("button", { name: /Offsite planning/ }).first()).toBeVisible();
  await expect(notice).toHaveCount(0);
});

test("the encrypted account's page shows the state, and switching off needs the name", async ({ page, guards }) => {
  // The server's refusal is made here, so the account stays encrypted: the
  // request never reaches the demo (#132).
  const path = "/api/accounts/private/encryption";
  guards.allowHTTPError(path, 401);
  const sent: { on: boolean; currentPassword: string; code: string }[] = [];
  await page.route(`**${path}`, async (route) => {
    sent.push(route.request().postDataJSON());
    await route.fulfill({ status: 401, contentType: "application/json", body: JSON.stringify({ error: "current password is wrong" }) });
  });
  await page.goto("/?view=accounts");
  const main = page.getByRole("main");
  const row = main.getByRole("row", { name: /private/ });
  await expect(row.getByText("Encrypted", { exact: true })).toBeVisible();

  await page.goto("/?view=accounts&id=private");
  const section = main.getByRole("region", { name: "Encryption" });
  await expect(section.getByText(/^On\. Subjects, addresses and the text/)).toBeVisible();
  await expect(section.getByRole("button", { name: "Switch on…" })).toHaveCount(0);
  await section.getByRole("button", { name: "Switch off…" }).click();

  const dialog = page.getByRole("dialog", { name: "Switch off encryption for “private”?" });
  await expect(dialog.getByLabel("Current password")).toBeFocused();
  // The demo admin has 2FA: the code is asked too.
  await expect(dialog.getByLabel("Authentication code")).toBeVisible();
  const off = dialog.getByRole("button", { name: "Switch off", exact: true });
  await expect(off).toBeDisabled();
  // The password and the code must be filled in too; nothing is sent here.
  await dialog.getByLabel("Current password").fill("not sent");
  await dialog.getByLabel("Authentication code").fill("000000");
  await expect(off).toBeDisabled();
  const name = dialog.getByLabel("Type private to confirm");
  await name.fill("privat");
  await expect(off).toBeDisabled();
  // Enter sends only once the button is enabled: nothing here (#132). A
  // disabled button shows no message, so the next step is the sync point:
  // exactly one request after its Enter proves no earlier one was sent.
  await dialog.getByLabel("Current password").press("Enter");
  await dialog.getByLabel("Authentication code").press("Enter");
  await name.press("Enter");
  await name.fill("private");
  await expect(off).toBeEnabled();
  // Enter in the name field sends the request; the refusal stays in the dialog.
  const refusal = dialog.getByText("The current password is wrong.");
  await name.press("Enter");
  await expect(refusal).toBeVisible();
  expect(sent).toEqual([{ on: false, currentPassword: "not sent", code: "000000" }]);
  // A refusal clears the password and the code: Enter in either field sends again.
  await expect(dialog.getByLabel("Current password")).toHaveValue("");
  await dialog.getByLabel("Current password").fill("again");
  await dialog.getByLabel("Authentication code").fill("111111");
  await dialog.getByLabel("Current password").press("Enter");
  await expect.poll(() => sent.length).toBe(2);
  await expect(dialog.getByLabel("Current password")).toHaveValue("");
  await dialog.getByLabel("Current password").fill("third");
  await dialog.getByLabel("Authentication code").fill("222222");
  await dialog.getByLabel("Authentication code").press("Enter");
  await expect.poll(() => sent.length).toBe(3);
  expect(sent[2]).toEqual({ on: false, currentPassword: "third", code: "222222" });
  // Cancel: the account stays encrypted for the search test.
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await expect(dialog).toBeHidden();
  await expect(section.getByRole("button", { name: "Switch off…" })).toBeFocused();
});
