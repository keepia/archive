// The message view on Carbon. The HTML of a mail stays in the sandboxed
// frame exactly as before #168 (the regression test below), remote images
// stay blocked until asked for, and journal mail shows its envelope in an
// accordion. The API is a stub; no network.
// #200, #203: the header is compact (the rest behind Details) and the
// conversation opens as an overlay over the message.
// #203: the frame allows the same origin (never scripts), so the app can
// size it to its content (frameFit.ts); there is no gate any more.
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { MessageView } from "./MessageView";
import type { ConversationEntry, Location, MessageDetail } from "./api";
import { applySettings, messagesFor, t } from "./i18n";
import { locationLabel } from "./format";

const id = "a".repeat(64);

function location(over: Partial<Location> = {}): Location {
  return {
    account: "personal", owner: null, folder: "INBOX", uid: 7, flags: [], internalDate: null, superseded: false, goneAt: null,
    lastSeenAt: "2026-10-01T10:00:00Z", envelope: null, filled: false, fill: null, import: null, retainUntil: null, ...over,
  };
}

function message(over: Partial<MessageDetail> = {}): MessageDetail {
  return {
    id, size: 1000, subject: "Photos from the weekend", from: "Sam Taylor <sam@example.org>", sentAt: "2026-10-01T09:00:00Z",
    sortAt: "2026-10-01T09:00:00Z", hasAttachment: false, messageId: "<m@example.org>", to: "alex@example.org", cc: "",
    dateHeader: "", text: "Hi Alex,\n\nsee you.\n\n> older\n>> oldest", hasHtml: true, truncated: false, parts: [],
    locations: [location()], retainUntil: null, remoteImagesRefused: false, ...over,
  };
}

/** matchMedia that answers the two-pane query (48rem): the desktop layout, or the phone one. */
function twoPane(on: boolean) {
  vi.stubGlobal("matchMedia", (query: string) =>
    ({
      matches: on && query.includes("48rem"),
      media: query,
      onchange: null,
      addEventListener: () => {},
      removeEventListener: () => {},
      addListener: () => {},
      removeListener: () => {},
      dispatchEvent: () => false,
    }) as MediaQueryList,
  );
}

let detail: MessageDetail;
let conversation: ConversationEntry[];
beforeEach(() => {
  applySettings({ language: "en", locale: "en" });
  detail = message();
  conversation = [];
  // The desktop layout unless a test says otherwise.
  twoPane(true);
  vi.stubGlobal(
    "fetch",
    vi.fn(async (path: string) => {
      const body = path.endsWith("/conversation") ? { messages: conversation, total: conversation.length, truncated: false } : detail;
      return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
    }),
  );
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  applySettings({ language: "en", locale: "en" });
});

async function show() {
  render(<MessageView id={id} open={() => {}} />);
  return screen.findByRole("article");
}

/** The sandbox exactly: the same origin (#203, measuring) and popups (links); no scripts, no forms, no top navigation. */
const sandbox = "allow-same-origin allow-popups allow-popups-to-escape-sandbox";
/** Never in the sandbox (regression): scripts would undo it together with the same origin. */
const forbidden = ["allow-scripts", "allow-forms", "allow-top-navigation", "allow-top-navigation-by-user-activation", "allow-modals", "allow-downloads"];

describe("the HTML frame (regression, #168 part 4b)", () => {
  it("keeps its sandbox, referrer policy and src, and blocks remote images until the button", async () => {
    const article = await show();
    const frame = within(article).getByTitle(t.messageContent) as HTMLIFrameElement;
    expect(frame.tagName).toBe("IFRAME");
    expect(frame.getAttribute("sandbox")).toBe(sandbox);
    for (const token of forbidden) expect(frame.getAttribute("sandbox")!.split(/\s+/), token).not.toContain(token);
    expect(frame.getAttribute("referrerpolicy")).toBe("no-referrer");
    // No remote images yet: the server's CSP for this URL allows only data: images.
    expect(frame.getAttribute("src")).toBe(`/api/messages/${id}/html`);
    // Nothing else the frame could inherit or be given.
    expect(frame.hasAttribute("srcdoc")).toBe(false);
    expect(frame.hasAttribute("allow")).toBe(false);
    expect(frame.className).toBe("message__frame");

    fireEvent.click(within(article).getByRole("button", { name: t.loadRemoteImages }));
    const withImages = within(article).getByTitle(t.messageContent) as HTMLIFrameElement;
    // A new frame, not a new src: no history entry for the images.
    expect(withImages).not.toBe(frame);
    expect(withImages.getAttribute("src")).toBe(`/api/messages/${id}/html?images=1`);
    expect(withImages.getAttribute("sandbox")).toBe(sandbox);
    for (const token of forbidden) expect(withImages.getAttribute("sandbox")!.split(/\s+/), token).not.toContain(token);
    expect(withImages.getAttribute("referrerpolicy")).toBe("no-referrer");
    expect(within(article).queryByRole("button", { name: t.loadRemoteImages })).toBeNull();
  });

  it("explains the remote-image button in a tooltip that does not rename it", async () => {
    const article = await show();
    const button = within(article).getByRole("button", { name: t.loadRemoteImages });
    const hint = document.getElementById(button.getAttribute("aria-describedby") ?? "");
    expect(hint?.textContent).toBe(t.remoteImagesHint);
  });

  it("starts with the images blocked again for the next message and for text/HTML switches", async () => {
    const article = await show();
    fireEvent.click(within(article).getByRole("button", { name: t.showText }));
    expect(within(article).queryByTitle(t.messageContent)).toBeNull();
    expect(within(article).getByText(/see you\./)).toBeTruthy();
    fireEvent.click(within(article).getByRole("button", { name: t.showHTML }));
    expect(within(article).getByTitle(t.messageContent).getAttribute("src")).toBe(`/api/messages/${id}/html`);
  });

  // The server loads no remote images for a mail with inline SVG or MathML
  // (remoteImagesRefused), so after the button the view says so; for any
  // other mail, and before the button, it says nothing.
  it("says after Load remote images that they stay blocked for a mail with SVG or MathML", async () => {
    detail = message({ remoteImagesRefused: true });
    const article = await show();
    expect(within(article).queryByText(t.remoteImagesRefused)).toBeNull();
    fireEvent.click(within(article).getByRole("button", { name: t.loadRemoteImages }));
    expect(within(article).getByTitle(t.messageContent).getAttribute("src")).toBe(`/api/messages/${id}/html?images=1`);
    expect(within(article).getByRole("status").textContent).toBe(t.remoteImagesRefused);
    fireEvent.click(within(article).getByRole("button", { name: t.showText }));
    expect(within(article).queryByText(t.remoteImagesRefused)).toBeNull();
  });

  it("gives no such hint for a mail whose remote images load", async () => {
    const article = await show();
    fireEvent.click(within(article).getByRole("button", { name: t.loadRemoteImages }));
    expect(within(article).getByTitle(t.messageContent).getAttribute("src")).toBe(`/api/messages/${id}/html?images=1`);
    expect(within(article).queryByText(t.remoteImagesRefused)).toBeNull();
  });

  it("shows text-only mail without a frame, with the quote folding", async () => {
    detail = message({ hasHtml: false });
    const article = await show();
    expect(within(article).queryByTitle(t.messageContent)).toBeNull();
    expect(within(article).queryByRole("button", { name: t.loadRemoteImages })).toBeNull();
    expect(within(article).getByText(t.showQuote)).toBeTruthy();
  });
});

describe("the message header", () => {
  it("shows the envelope of journal mail and the origin of imported mail in an accordion, closed", async () => {
    detail = message({
      locations: [
        location({ account: "journal", envelope: { mailFrom: "sam@example.org", rcptTo: ["alex@example.org", "bcc@example.org"], receivedAt: "2026-10-01T09:00:01Z", clientIp: "192.0.2.1", helo: "mx.example.org" } }),
        location({ account: "archive", folder: "INBOX", uid: 8, filled: true, import: { id: 1, label: "old-mails" } }),
      ],
    });
    const article = await show();
    fireEvent.click(within(article).getByRole("button", { name: t.details }));
    const envelope = within(article).getByRole("button", { name: t.envelope("journal") });
    const origin = within(article).getByRole("button", { name: t.origin("archive") });
    expect(envelope.getAttribute("aria-expanded")).toBe("false");
    expect(origin.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(envelope);
    expect(envelope.getAttribute("aria-expanded")).toBe("true");
    const panel = document.getElementById(envelope.getAttribute("aria-controls")!)!;
    expect(panel.textContent).toContain("bcc@example.org");
    expect(panel.textContent).toContain(t.envelopeHint);
    fireEvent.click(origin);
    expect(document.getElementById(origin.getAttribute("aria-controls")!)!.textContent).toContain(t.originImportedFrom("old-mails"));
  });

  it("explains renumbered and gone locations in toggletips (#310)", async () => {
    const old = location({ folder: "Old", superseded: true });
    const gone = location({ folder: "Gone", goneAt: "2026-10-02T00:00:00Z" });
    detail = message({ locations: [location(), old, gone] });
    const article = await show();
    fireEvent.click(within(article).getByRole("button", { name: t.details }));
    // A location without a hint is a plain tag, not a button.
    expect(within(article).getByText("personal / INBOX").closest("button")).toBeNull();
    for (const [l, hint] of [
      [old, t.renumberedHint],
      [gone, t.goneFromServerHint],
    ] as const) {
      // Named by the location, not by Carbon's English default label.
      const button = within(article).getByRole("button", { name: locationLabel(l) });
      const tip = button.closest(".cds--toggletip")!;
      const content = document.getElementById(button.getAttribute("aria-controls")!)!;
      expect(content.textContent).toBe(hint);
      expect(tip.contains(content)).toBe(true);
      // A plain tag as a span inside: no button and no div in the button.
      expect(button.querySelector("button, div")).toBeNull();
      expect(button.querySelector("span.cds--tag")?.textContent).toBe(locationLabel(l));
      expect(button.getAttribute("aria-expanded")).toBe("false");
      expect(tip.className).not.toContain("cds--toggletip--open");
      fireEvent.click(button);
      expect(button.getAttribute("aria-expanded")).toBe("true");
      expect(tip.className).toContain("cds--toggletip--open");
      fireEvent.keyDown(button, { key: "Escape" });
      expect(button.getAttribute("aria-expanded")).toBe("false");
      expect(tip.className).not.toContain("cds--toggletip--open");
      expect(document.activeElement).toBe(button);
    }
    expect(document.body.innerHTML).not.toContain("Show information");
  });

  it("keeps the focus on a clicked toggletip button, so Escape closes it from there and not from the body (Safari on macOS, pklnx/archivum#133)", async () => {
    detail = message({ locations: [location(), location({ folder: "Gone", goneAt: "2026-10-02T00:00:00Z" })] });
    const article = await show();
    fireEvent.click(within(article).getByRole("button", { name: t.details }));
    const button = within(article).getByRole("button", { name: locationLabel(location({ folder: "Gone", goneAt: "2026-10-02T00:00:00Z" })) });
    const tip = button.closest(".cds--toggletip")!;
    // A press on the button keeps the focus where it is (the default is prevented); a press on the hint is untouched.
    expect(fireEvent.mouseDown(button)).toBe(false);
    expect(fireEvent.mouseDown(button.querySelector("span")!)).toBe(false);
    expect(fireEvent.mouseDown(document.getElementById(button.getAttribute("aria-controls")!)!)).toBe(true);
    // jsdom's click focuses nothing; the handler does.
    expect(document.activeElement).not.toBe(button);
    fireEvent.click(button);
    expect(tip.className).toContain("cds--toggletip--open");
    expect(document.activeElement).toBe(button);
    // An Escape with the focus on the body is nobody's here: the hint stays.
    fireEvent.keyDown(document.body, { key: "Escape" });
    expect(tip.className).toContain("cds--toggletip--open");
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    expect(tip.className).not.toContain("cds--toggletip--open");
    expect(document.activeElement).toBe(button);
    // A click on the hint's text does not focus the button.
    act(() => button.blur());
    fireEvent.click(button);
    fireEvent.click(button);
    expect(tip.className).not.toContain("cds--toggletip--open");
    act(() => button.blur());
    fireEvent.click(document.getElementById(button.getAttribute("aria-controls")!)!);
    expect(document.activeElement).not.toBe(button);
  });

  it("names a shared account's location with its owner and shows no hold for it (#389)", async () => {
    // The server leaves onHold out for shared locations and computes the
    // message's from own ones only (decision 12); the view reads only the
    // message-level onHold.
    detail = message({ locations: [location(), location({ account: "work", owner: "anna", retainUntil: "2034-12-31T23:00:00Z" })], retainUntil: "2034-12-31T23:00:00Z" });
    const article = await show();
    fireEvent.click(within(article).getByRole("button", { name: t.details }));
    expect(within(article).getByText("work (anna) / INBOX")).toBeTruthy();
    expect(within(article).getByText("personal / INBOX")).toBeTruthy();
    expect(within(article).queryByText(t.onLegalHold)).toBeNull();
  });

  it("speaks German, Carbon's texts included", async () => {
    applySettings({ language: "de", locale: "de" });
    const de = messagesFor("de");
    detail = message({
      locations: [
        location({ account: "journal", envelope: { mailFrom: "", rcptTo: ["alex@example.org"], receivedAt: "2026-10-01T09:00:01Z", clientIp: "", helo: "" } }),
        location({ folder: "Old", superseded: true }),
      ],
      parts: [{ index: 2, contentType: "application/pdf", filename: "Lease.pdf", size: 2048, attachment: true, inline: false }],
      truncated: true,
    });
    const article = await show();
    fireEvent.click(within(article).getByRole("button", { name: de.details }));
    expect(within(article).getByRole("button", { name: de.loadRemoteImages })).toBeTruthy();
    // The location's toggletip is named by the German location text (#310).
    expect(within(article).getByRole("button", { name: `personal / Old (${de.renumbered})` }).getAttribute("aria-expanded")).toBe("false");
    expect(within(article).getByRole("button", { name: de.envelope("journal") })).toBeTruthy();
    expect(within(article).getByRole("list", { name: de.attachments })).toBeTruthy();
    const html = document.body.innerHTML;
    for (const s of ["Load remote images", "Show text", "Download", "Envelope", "Found in", "Attachments", "renumbered", "title", "Close", "Dismiss"]) {
      expect(html, s).not.toContain(`>${s}`);
    }
    for (const s of ["Remote images can", "The server renumbered", "very large", "Show information"]) expect(html, s).not.toContain(s);
  });
});

const other = (n: number) => String(n).repeat(64).slice(0, 64);
/** A conversation of six with the open message 4th. */
const six = (): ConversationEntry[] =>
  [1, 2, 3, 4, 5, 6].map((n) => ({
    id: n === 4 ? id : other(n),
    subject: `Message ${n}`,
    from: "Sam Taylor <sam@example.org>",
    sentAt: `2026-10-0${n}T09:00:00Z`,
    sortAt: `2026-10-0${n}T09:00:00Z`,
    relation: n === 4 ? "self" : "thread",
  }));

const journal = () =>
  message({
    cc: "robin@example.org",
    locations: [location({ account: "journal", envelope: { mailFrom: "sam@example.org", rcptTo: ["alex@example.org"], receivedAt: "2026-10-01T09:00:01Z", clientIp: "", helo: "" } })],
  });

/** Whether the text shows: in the article, and not behind a closed Details. */
const shown = (article: HTMLElement, text: string) => {
  const el = within(article).queryByText(text);
  return el !== null && el.closest("[hidden]") === null;
};

describe("the compact header on phones (#200, #203)", () => {
  beforeEach(() => twoPane(false));

  it("shows the clamped subject and a byline, and puts the rest behind a closed Details toggle", async () => {
    detail = journal();
    const article = await show();
    const h1 = within(article).getByRole("heading", { level: 1 });
    expect(h1.textContent).toBe(detail.subject);
    expect(h1.className).toContain("message__subject--clamped");
    const byline = article.querySelector(".message__byline")!;
    const time = byline.querySelector("time")!;
    expect(byline.textContent).toBe(`Sam Taylor · ${time.textContent}`);
    expect(time.getAttribute("dateTime")).toBe(detail.sentAt);
    expect(time.textContent).not.toBe("");

    const terms = () => within(article).queryAllByRole("term").map((el) => el.textContent);
    expect(terms()).toEqual([]);
    const toggle = within(article).getByRole("button", { name: t.details });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    const panel = document.getElementById(toggle.getAttribute("aria-controls")!)!;
    expect(panel.hidden).toBe(true);
    expect(within(article).queryByRole("button", { name: t.envelope("journal") })).toBeNull();
    expect(shown(article, "journal / INBOX")).toBe(false);
    expect(shown(article, "Sam Taylor <sam@example.org>")).toBe(false);

    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(panel.hidden).toBe(false);
    expect(h1.className).not.toContain("message__subject--clamped");
    expect(terms()).toEqual([t.from, t.to, t.cc, t.date, t.foundIn, t.retentionEnds]);
    expect(shown(article, "Sam Taylor <sam@example.org>")).toBe(true);
    expect(shown(article, "alex@example.org")).toBe(true);
    expect(shown(article, "journal / INBOX")).toBe(true);
    expect(within(article).getByRole("button", { name: t.envelope("journal") })).toBeTruthy();
    // Each field once: no hidden copy for the other layout.
    expect(within(article).getAllByText("robin@example.org")).toHaveLength(1);
  });

  it("has the actions in one row: icon buttons named as before, remote images as text, Details and Conversation as icons", async () => {
    conversation = six();
    const article = await show();
    const toggle = within(article).getByRole("button", { name: t.showText });
    expect(within(article).getByRole("button", { name: t.loadRemoteImages }).textContent).toBe(t.loadRemoteImages);
    const download = within(article).getByRole("link", { name: t.downloadEml });
    expect(download.getAttribute("href")).toBe(`/api/messages/${id}/raw`);
    expect(download.hasAttribute("download")).toBe(true);
    expect(within(article).getByRole("button", { name: t.details }).textContent).toBe("");
    const conv = await within(article).findByRole("button", { name: "Conversation (6)" });
    // The icon and the count; the full name is the tooltip.
    expect(conv.textContent).toBe("6");
    expect(conv.getAttribute("aria-haspopup")).toBe("dialog");
    fireEvent.click(toggle);
    expect(within(article).getByRole("button", { name: t.showHTML })).toBeTruthy();
    expect(within(article).queryByTitle(t.messageContent)).toBeNull();
  });
});

describe("the compact header on desktop (#203)", () => {
  it("shows From and Date, the rest behind Details; the icon buttons are named as before", async () => {
    detail = journal();
    conversation = six();
    const article = await show();
    const terms = () => within(article).queryAllByRole("term").map((el) => el.textContent);
    expect(terms()).toEqual([t.from, t.date]);
    expect(shown(article, "Sam Taylor <sam@example.org>")).toBe(true);
    expect(within(article).getByRole("heading", { level: 1 }).className).not.toContain("clamped");
    expect(shown(article, "alex@example.org")).toBe(false);
    expect(shown(article, "journal / INBOX")).toBe(false);
    expect(within(article).queryByRole("button", { name: t.envelope("journal") })).toBeNull();
    expect(within(article).getByRole("button", { name: t.showText }).textContent).toBe("");
    expect(within(article).getByRole("link", { name: t.downloadEml })).toBeTruthy();
    expect((await within(article).findByRole("button", { name: "Conversation (6)" })).textContent).toBe("Conversation (6)");

    const toggle = within(article).getByRole("button", { name: t.details });
    expect(toggle.textContent).toBe(t.details);
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(terms()).toEqual([t.from, t.date, t.to, t.cc, t.foundIn, t.retentionEnds]);
    expect(shown(article, "journal / INBOX")).toBe(true);
    expect(within(article).getByRole("button", { name: t.envelope("journal") })).toBeTruthy();
  });

  it("names the toggle in German", async () => {
    applySettings({ language: "de", locale: "de" });
    conversation = six();
    const article = await show();
    expect(await within(article).findByRole("button", { name: "Konversation (6)" })).toBeTruthy();
  });
});

describe("the conversation overlay (#203)", () => {
  async function toggle() {
    const article = await show();
    return { article, button: await within(article).findByRole("button", { name: "Conversation (6)" }) };
  }

  it("is closed by default", async () => {
    conversation = six();
    const { button } = await toggle();
    expect(button.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByText("Message 1")).toBeNull();
  });

  it("opens as a modal dialog with all messages, the focus on the open one; Escape closes it and focuses the toggle", async () => {
    conversation = six();
    const { article, button } = await toggle();
    fireEvent.click(button);
    const dialog = screen.getByRole("dialog", { name: t.conversation });
    expect(dialog.getAttribute("aria-modal")).toBe("true");
    expect(button.getAttribute("aria-expanded")).toBe("true");
    // No fold: all six.
    expect(within(dialog).getAllByRole("listitem")).toHaveLength(6);
    expect(within(dialog).queryByRole("button", { name: /^Show/ })).toBeNull();
    expect(document.activeElement?.getAttribute("aria-current")).toBe("true");
    expect(document.activeElement?.textContent).toContain("Message 4");
    // Everything outside the panel is inert.
    expect(article.closest("[inert]")).not.toBeNull();
    expect(dialog.closest("[inert]")).toBeNull();

    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(article.closest("[inert]")).toBeNull();
    expect(document.activeElement).toBe(button);
    expect(button.getAttribute("aria-expanded")).toBe("false");
  });

  it("keeps Tab and the arrow keys inside", async () => {
    conversation = six();
    const { button } = await toggle();
    fireEvent.click(button);
    const dialog = screen.getByRole("dialog");
    const focused = () => document.activeElement?.textContent ?? "";
    fireEvent.keyDown(document.activeElement!, { key: "ArrowDown" });
    expect(focused()).toContain("Message 5");
    fireEvent.keyDown(document.activeElement!, { key: "End" });
    expect(focused()).toContain("Message 6");
    fireEvent.keyDown(document.activeElement!, { key: "Tab" });
    expect(focused()).toContain("Message 1");
    fireEvent.keyDown(document.activeElement!, { key: "Tab", shiftKey: true });
    expect(focused()).toContain("Message 6");
    fireEvent.keyDown(document.activeElement!, { key: "Home" });
    expect(focused()).toContain("Message 1");
    fireEvent.keyDown(document.activeElement!, { key: "ArrowUp" });
    expect(focused()).toContain("Message 6");
    expect(dialog.contains(document.activeElement)).toBe(true);
  });

  // A click on the title, the padding or a date focuses the dialog itself, not body (#311): its keys still work.
  it("takes the focus itself; Escape from there closes it and focuses the toggle", async () => {
    conversation = six();
    const { button } = await toggle();
    fireEvent.click(button);
    const dialog = screen.getByRole("dialog", { name: t.conversation });
    expect(dialog.getAttribute("tabindex")).toBe("-1");
    dialog.focus();
    expect(document.activeElement).toBe(dialog);
    // The focus inside the panel does not close it.
    expect(screen.getByRole("dialog")).toBe(dialog);
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(button);
  });

  it("goes from the dialog itself to the first entry with Tab and ArrowDown, to the last with Shift+Tab and ArrowUp", async () => {
    conversation = six();
    const { button } = await toggle();
    fireEvent.click(button);
    const dialog = screen.getByRole("dialog");
    const focused = () => document.activeElement?.textContent ?? "";
    for (const [k, shiftKey, to] of [
      ["Tab", false, "Message 1"],
      ["ArrowDown", false, "Message 1"],
      ["Home", false, "Message 1"],
      ["Tab", true, "Message 6"],
      ["ArrowUp", false, "Message 6"],
      ["End", false, "Message 6"],
    ] as const) {
      dialog.focus();
      fireEvent.keyDown(dialog, { key: k, shiftKey });
      expect(focused(), `${shiftKey ? "Shift+" : ""}${k}`).toContain(to);
    }
  });

  it("closes on a scrim click (focus back on the toggle) and on a click elsewhere", async () => {
    conversation = six();
    const { button } = await toggle();
    fireEvent.click(button);
    fireEvent.click(document.querySelector(".conversation-overlay__scrim")!);
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(button);

    fireEvent.click(button);
    expect(screen.getByRole("dialog")).toBeTruthy();
    const elsewhere = document.createElement("button");
    document.body.append(elsewhere);
    fireEvent.pointerDown(elsewhere);
    expect(screen.queryByRole("dialog")).toBeNull();
    elsewhere.remove();
  });

  it("opens a picked message and focuses its subject", async () => {
    conversation = six();
    const open = vi.fn();
    const { rerender } = render(<MessageView id={id} open={open} />);
    fireEvent.click(await screen.findByRole("button", { name: "Conversation (6)" }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: /Message 2/ }));
    expect(open).toHaveBeenCalledWith(other(2));
    detail = message({ id: other(2), subject: "Message 2" });
    rerender(<MessageView id={other(2)} open={open} />);
    const h1 = await screen.findByRole("heading", { level: 1, name: "Message 2" });
    expect(document.activeElement).toBe(h1);
  });

  it("shows the server's note on messages not returned", async () => {
    conversation = six();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (path: string) => {
        const body = path.endsWith("/conversation") ? { messages: conversation, total: 9, truncated: true } : detail;
        return new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
      }),
    );
    const article = await show();
    fireEvent.click(await within(article).findByRole("button", { name: "Conversation (9)" }));
    expect(within(screen.getByRole("dialog")).getByText(t.earlierNotShown(3))).toBeTruthy();
  });
});

describe("no frame gate (#203)", () => {
  it("has no hint and no pointer-events style: the frame is as tall as the mail", async () => {
    const article = await show();
    const frame = within(article).getByTitle(t.messageContent) as HTMLIFrameElement;
    expect(frame.getAttribute("style") ?? "").not.toContain("pointer-events");
    expect(frame.parentElement!.getAttribute("style") ?? "").not.toContain("pointer-events");
    expect(within(article).queryByRole("button", { name: /full message/i })).toBeNull();
    expect(within(article).queryByText("Show full message")).toBeNull();
  });
});

describe("the focus when a message shows (#311)", () => {
  it("moves the focus to Download when Load remote images removes itself", async () => {
    const article = await show();
    const button = within(article).getByRole("button", { name: t.loadRemoteImages });
    button.focus();
    fireEvent.click(button);
    expect(within(article).queryByRole("button", { name: t.loadRemoteImages })).toBeNull();
    const download = within(article).getByRole("link", { name: t.downloadEml });
    expect(document.activeElement).toBe(download);
  });

  it("focuses the subject on a pending request, and when the focus is lost; otherwise leaves it where it is", async () => {
    const elsewhere = document.createElement("button");
    document.body.append(elsewhere);
    elsewhere.focus();
    const request = { current: true };
    const { unmount } = render(<MessageView id={id} open={() => {}} focusRequest={request} />);
    const h1 = await screen.findByRole("heading", { level: 1 });
    expect(document.activeElement).toBe(h1);
    expect(request.current).toBe(false);
    unmount();
    // No request, the focus somewhere real: it stays.
    elsewhere.focus();
    const second = render(<MessageView id={id} open={() => {}} focusRequest={request} />);
    await screen.findByRole("heading", { level: 1 });
    expect(document.activeElement).toBe(elsewhere);
    second.unmount();
    // No request, the focus lost: the subject takes it.
    elsewhere.remove();
    expect(document.activeElement).toBe(document.body);
    render(<MessageView id={id} open={() => {}} focusRequest={request} />);
    const h1b = await screen.findByRole("heading", { level: 1 });
    expect(document.activeElement).toBe(h1b);
  });

  it("focuses the load error on a pending request", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ error: "boom" }), { status: 500, headers: { "Content-Type": "application/json" } })));
    const elsewhere = document.createElement("button");
    document.body.append(elsewhere);
    elsewhere.focus();
    const request = { current: true };
    render(<MessageView id={id} open={() => {}} focusRequest={request} />);
    const note = await screen.findByText((_, el) => el?.tagName === "P" && el.classList.contains("message__note"));
    expect(note.tabIndex).toBe(-1);
    expect(document.activeElement).toBe(note);
    expect(request.current).toBe(false);
    elsewhere.remove();
  });
});

// useAsync: a request the browser cancelled, not the page, fails with a
// TypeError and is asked once more before an error shows (pklnx/archivum#220).
it("shows the message after one request the browser cancelled, with two requests", async () => {
  const answer = vi.mocked(fetch).getMockImplementation()!;
  let failed = false;
  const calls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (path: string, init?: RequestInit) => {
      calls.push(path);
      if (!failed && !path.endsWith("/conversation")) {
        failed = true;
        throw new TypeError("Failed to fetch");
      }
      return answer(path, init);
    }),
  );
  await show();
  expect(screen.getByRole("heading", { level: 1 }).textContent).toBe("Photos from the weekend");
  expect(screen.queryByText(/Failed to fetch/)).toBeNull();
  expect(calls.filter((c) => !c.endsWith("/conversation"))).toHaveLength(2);
});
