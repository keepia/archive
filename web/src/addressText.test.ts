import { afterEach, describe, expect, it } from "vitest";
import { addressText, addressTextFor, periodText } from "./addressText";
import { applySettings, languages } from "./i18n";

afterEach(() => applySettings({ language: "en", locale: "en" }));

// The texts of access by address (pklnx/archivum#128). `const de: typeof
// en` makes a missing German key a type error; this checks that no text
// is empty or of another kind. Counter-proof: set a German text to "": the
// first test fails.
describe("access by address texts", () => {
  it("translates every text", () => {
    const en = addressTextFor("en");
    for (const l of languages) {
      const other = addressTextFor(l);
      expect(Object.keys(other).sort(), l).toEqual(Object.keys(en).sort());
      for (const key of Object.keys(en) as (keyof typeof en)[]) {
        expect(typeof other[key], `${l}.${key}`).toBe(typeof en[key]);
        if (typeof other[key] === "string") expect(other[key], `${l}.${key}`).not.toBe("");
      }
    }
  });

  it("follows the UI language", () => {
    expect(addressText().title).toBe("Access by address");
    applySettings({ language: "de", locale: "de" });
    expect(addressText().title).toBe("Zugriff über Adressen");
  });

  // Counter-proof: format the days with new Date("YYYY-MM-DD") (UTC
  // midnight) instead of local days: west of UTC the day before shows
  // (AddressAccess.west.timezone.test.tsx); here the wording.
  it("writes a period with an open or a last day", () => {
    applySettings({ language: "en", locale: "en-US" });
    expect(periodText("2026-03-01", null)).toBe("from Mar 1, 2026");
    expect(periodText("2026-03-01", "2026-03-31")).toBe("Mar 1, 2026 to Mar 31, 2026");
    applySettings({ language: "de", locale: "de" });
    expect(periodText("2026-03-01", null)).toBe("ab 01.03.2026");
    expect(periodText("2026-03-01", "2026-03-31")).toBe("01.03.2026 bis 31.03.2026");
  });
});
