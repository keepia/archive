// The chunks that load on demand (#288), by the module name Rolldown gives
// them (`AccountsPage-<hash>.js`). One list for the bundle check
// (check-dist.mjs) and the e2e suite (e2e/lazy.spec.ts). A new lazy view
// adds its module here.
export const lazyChunks = ["AccountsPage", "UsersPage", "RetentionPage", "StoragePage", "LogPage", "Profile", "ShortcutsModal", "FilterPanel", "AuditorAccess", "AuditorShell", "Setup", "DeviceSignIn"];

// The language chunks (#16): one module of texts per language (src/i18n.<l>.ts),
// loaded before the first render, only the active one. They are not lazy
// views: check-dist counts the largest one into the initial JS. A new language
// adds its module here (and to `languages` in src/i18n.ts).
export const languageChunks = ["i18n.en", "i18n.de"];

// The most initial JS the mail view may load, in raw bytes: the entry chunk
// and every chunk it imports statically, plus the largest language chunk. 579 000 is the #282 "Done when"
// (the bundle size #186 measured). Raise it only in a PR that says why;
// above 579 000 the #282 "Done when" no longer holds.
export const initialBudget = 579_000;

/** Whether a file in dist/assets is the chunk of the lazy module `name`. */
export function isChunkOf(file, name) {
  return new RegExp(`^${name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}-[A-Za-z0-9_-]+\\.js$`).test(file);
}
