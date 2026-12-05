import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

// A string of a lazy page shows in both languages (#16). Every language is
// one chunk and every page uses it, so the lazy chunks carry no texts of
// their own. Each case starts from an empty module registry and loads only
// the one language (the test setup preloads both, which would hide a page
// that relied on the other).
afterEach(() => {
  cleanup();
  vi.resetModules();
  localStorage.clear();
});

for (const [language, heading, label] of [
  ["en", "Keyboard shortcuts", "Language"],
  ["de", "Tastenkürzel", "Sprache"],
] as const) {
  describe(`lazy pages in ${language}`, () => {
    async function load() {
      vi.resetModules();
      const i18n = await import("./i18n");
      await i18n.prepare({ language, locale: "auto" }, ["en-US"]);
      i18n.applySettings({ language, locale: "auto" }, ["en-US"]);
      return i18n;
    }

    it("shows the shortcuts overview (a lazy chunk) in the language", async () => {
      const i18n = await load();
      const { ShortcutsModal } = await import("./ShortcutsModal");
      render(<ShortcutsModal onClose={() => {}} opener={null} />);
      expect(screen.getByRole("dialog", { name: heading })).toBeTruthy();
      expect(i18n.t.shortcuts).toBe(heading);
    });

    it("shows the profile's display settings (a lazy chunk) in the language", async () => {
      const i18n = await load();
      const { DisplaySettings } = await import("./Profile");
      render(<DisplaySettings />);
      expect(screen.getByLabelText(label)).toBeTruthy();
      expect(i18n.lang).toBe(language);
      // Only this language is loaded.
      expect(() => i18n.messagesFor(language === "en" ? "de" : "en")).toThrow("is not loaded");
    });
  });
}
