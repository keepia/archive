// UI texts in English and German. The language and the formats of dates
// and numbers are settings of each user (profile page); "auto" follows the
// browser: German if the first supported preference is German, English
// otherwise.
//
// The dictionaries are one module per language (i18n.en.ts, i18n.de.ts), and
// only the active language loads, before the first render (#16): start.ts
// waits for it, the login gate loads the language of the session's user, and
// the profile loads a newly chosen language before it applies it. Until a
// language is applied, reading `t` throws.
import type { Messages } from "./i18n.en";

export type { Messages };

/** The UI languages, in the order of the language choice. */
export const languages = ["en", "de"] as const;

/** A UI language: one per dictionary module (i18n.<lang>.ts). */
export type Lang = (typeof languages)[number];

/** The name of each language in that language, for the language choice. */
export const languageNames: Record<Lang, string> = { en: "English", de: "Deutsch" };

const loaded: Partial<Record<Lang, Messages>> = {};
const loading: Partial<Record<Lang, Promise<void>>> = {};

const importers: Record<Lang, () => Promise<Messages>> = {
  en: () => import("./i18n.en").then((m) => m.en),
  de: () => import("./i18n.de").then((m) => m.de),
};

/**
 * Loads the dictionary of a language once. A failed load is not remembered,
 * so a later call tries again.
 */
export function loadLanguage(l: Lang): Promise<void> {
  if (loaded[l]) return Promise.resolve();
  return (loading[l] ??= importers[l]().then(
    (m) => {
      loaded[l] = m;
      delete loading[l];
    },
    (err: unknown) => {
      delete loading[l];
      throw err;
    },
  ));
}

/** The language of a browser preference like "de-AT", if there is a dictionary. */
function langOf(pref: string): Lang | undefined {
  const p = pref.toLowerCase();
  return languages.find((l) => p === l.toLowerCase() || p.startsWith(`${l.toLowerCase()}-`));
}

/** The canonical form of a BCP 47 tag, or undefined if it is not one. */
export function canonical(tag: string): string | undefined {
  try {
    return Intl.getCanonicalLocales(tag)[0];
  } catch {
    return undefined;
  }
}

function browserPrefs(): readonly string[] {
  return navigator.languages ?? [navigator.language];
}

/**
 * The first supported language in the browser's preferences, with the full
 * tag as locale for dates and numbers (en-GB keeps day-month order).
 */
export function detectLocale(prefs: readonly string[] = browserPrefs()): { lang: Lang; locale: string } {
  for (const p of prefs) {
    const l = langOf(p);
    if (l) return { lang: l, locale: canonical(p) ?? l };
  }
  return { lang: "en", locale: "en" };
}

/**
 * A user's UI settings as the server stores them: "auto" (follow the
 * browser) or a tag. Values the UI cannot use count as "auto".
 */
export type Settings = { language: string; locale: string };

const automatic: Settings = { language: "auto", locale: "auto" };

/**
 * The language and locale for settings and browser preferences. A chosen
 * language with automatic formats takes the first browser preference in
 * that language, else the bare language: Deutsch on an en-GB browser gives
 * "de", not English month names inside German text.
 */
export function resolve(s: Settings, prefs: readonly string[]): { lang: Lang; locale: string } {
  const detected = detectLocale(prefs);
  const chosen = languages.find((l) => l === s.language);
  const lang = chosen ?? detected.lang;
  let loc = s.locale === "auto" ? undefined : canonical(s.locale);
  if (!loc && chosen) {
    const pref = prefs.find((p) => langOf(p) === chosen);
    loc = (pref && canonical(pref)) ?? chosen;
  }
  return { lang, locale: loc ?? detected.locale };
}

/** Whether the page must reload to show next instead of current. */
export function needsReload(next: Settings, current: Settings, prefs: readonly string[] = browserPrefs()): boolean {
  const a = resolve(next, prefs);
  const b = resolve(current, prefs);
  return a.lang !== b.lang || a.locale !== b.locale;
}

const KEY = "mail-archive.language";

/**
 * The settings of the last user in this browser, for the screens shown
 * before login. Missing, invalid or blocked storage gives "auto".
 */
export function storedSettings(): Settings {
  try {
    const v: unknown = JSON.parse(localStorage.getItem(KEY) ?? "null");
    if (v && typeof v === "object" && "language" in v && "locale" in v) {
      const { language, locale } = v;
      if (typeof language === "string" && typeof locale === "string") return { language, locale };
    }
  } catch {
    // invalid or blocked storage
  }
  return automatic;
}

/**
 * The UI texts in the chosen language. Reading them before applySettings
 * has run throws: nothing may render before the language is loaded.
 */
export let t: Messages = new Proxy({} as Messages, {
  get() {
    throw new Error("t read before applySettings");
  },
});
/** The UI language. */
export let lang: Lang = "en";
/** The locale for dates and numbers. */
export let locale = "en";
/** The applied settings. */
export let settings: Settings = automatic;

/** Loads the language that settings s resolve to (see applySettings). */
export function prepare(s: Settings, prefs: readonly string[] = browserPrefs()): Promise<void> {
  return loadLanguage(resolve(s, prefs).lang);
}

/** Remembers settings in this browser, without applying them. */
export function storeSettings(s: Settings) {
  try {
    localStorage.setItem(KEY, JSON.stringify(s));
  } catch {
    // not persisted
  }
}

/**
 * Applies settings to t, lang, locale and <html lang>, and remembers them
 * in this browser. Other modules import t, lang and locale as live
 * bindings, so what renders afterwards uses the new values; what is on
 * screen already does not change. The language must be loaded (prepare);
 * if it is not, this throws and changes nothing.
 */
export function applySettings(s: Settings, prefs: readonly string[] = browserPrefs()) {
  const next = resolve(s, prefs);
  t = messagesFor(next.lang);
  lang = next.lang;
  locale = next.locale;
  settings = s;
  document.documentElement.lang = lang;
  storeSettings(s);
}

/** The texts of a loaded language. */
export function messagesFor(l: Lang): Messages {
  const m = loaded[l];
  if (!m) throw new Error(`language "${l}" is not loaded`);
  return m;
}

/**
 * The translateWithId prop for Carbon components that ask for their texts by
 * message id (for example "carbon.table.batch.cancel"): the text from
 * t.carbon.ids in the current language. A missing id shows as itself, so the
 * German rendering tests of each component find it.
 */
export function translateWithId(id: string): string {
  return t.carbon.ids[id] ?? id;
}
