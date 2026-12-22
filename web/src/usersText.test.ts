import { afterEach, describe, expect, it } from "vitest";
import { applySettings, languages } from "./i18n";
import { usersText, usersTextFor } from "./usersText";

afterEach(() => applySettings({ language: "en", locale: "en" }));

describe("users texts (#470)", () => {
  it("translates every text", () => {
    const en = usersTextFor("en");
    for (const l of languages) {
      const other = usersTextFor(l);
      expect(Object.keys(other).sort(), l).toEqual(Object.keys(en).sort());
      for (const key of Object.keys(en) as (keyof typeof en)[]) {
        expect(typeof other[key], `${l}.${key}`).toBe(typeof en[key]);
        if (typeof other[key] === "string") expect(other[key], `${l}.${key}`).not.toBe("");
      }
    }
  });

  it("follows the UI language", () => {
    expect(usersText().groupsTitle).toBe("Groups");
    applySettings({ language: "de", locale: "de" });
    expect(usersText().groupsTitle).toBe("Gruppen");
  });
});

// The group change texts with access by address (pklnx/archivum#128, the
// approved wording). Counter-proof: drop the access part of groupChanged
// (or of changeGroupText) in either language: its expectation fails.
describe("group change texts with access by address", () => {
  it("name access by address in the dialog and count the ended entries, in English", () => {
    const en = usersTextFor("en");
    expect(en.changeGroupText("bob", "Meier")).toBe("Shares, auditor grants and access by address between bob and users of Meier end. The accounts bob owns move along.");
    expect(en.groupChanged("bob", "Meier", 1, 0)).toBe("bob is now in Meier. 1 share ended.");
    expect(en.groupChanged("bob", "Meier", 0, 0, 1)).toBe("bob is now in Meier. No shares ended. Access by address ended: 1 entry.");
    expect(en.groupChanged("bob", "Meier", 2, 1, 3)).toBe("bob is now in Meier. 2 shares ended. 1 auditor grant ended. Access by address ended: 3 entries.");
  });

  it("in German", () => {
    const de = usersTextFor("de");
    expect(de.changeGroupText("bob", "Meier")).toBe("Freigaben, Prüferzugänge und Zugriffe über Adressen zwischen bob und Benutzern von Meier enden. Die Konten von bob ziehen mit um.");
    expect(de.groupChanged("bob", "Meier", 1, 0)).toBe("bob ist jetzt in Meier. 1 Freigabe endete.");
    expect(de.groupChanged("bob", "Meier", 0, 0, 1)).toBe("bob ist jetzt in Meier. Keine Freigabe endete. Zugriff über Adressen beendet: 1 Eintrag.");
    expect(de.groupChanged("bob", "Meier", 2, 1, 3)).toBe("bob ist jetzt in Meier. 2 Freigaben endeten. 1 Prüferzugang endete. Zugriff über Adressen beendet: 3 Einträge.");
  });
});
