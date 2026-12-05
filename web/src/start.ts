// The start of the app (#16): the active language loads before anything
// renders, because the texts of a language are a chunk of their own. If the
// load fails (offline after an upgrade, say), a plain message with a reload
// button replaces the app. No top-level await here or in main.tsx: it would
// move the shared code into more chunks and grow the initial bundle.

type Steps = {
  /** Loads the active language (i18n.prepare of the stored settings). */
  load: () => Promise<void>;
  /** Applies it (i18n.applySettings of the stored settings). */
  apply: () => void;
  /** Renders the app. */
  render: () => void;
  /** Shows that the start failed; gets the error of the load. */
  onFail: (error: unknown) => void;
};

/** Loads the language, applies it, renders; on a failed load only onFail runs. */
export function start({ load, apply, render, onFail }: Steps): void {
  load().then(
    () => {
      apply();
      render();
    },
    (error: unknown) => onFail(error),
  );
}

/**
 * The start-up failure screen: plain DOM, no React and no dictionary (the
 * dictionary is what failed to load), so it shows both languages at once.
 */
export function showStartFailure(root: HTMLElement, reload: () => void = () => location.reload()): void {
  root.replaceChildren();
  const box = document.createElement("div");
  box.setAttribute("role", "alert");
  box.className = "app-start-failure";
  for (const [lang, text] of [
    ["en", "The page could not be loaded."],
    ["de", "Die Seite konnte nicht geladen werden."],
  ] as const) {
    const p = document.createElement("p");
    p.lang = lang;
    p.textContent = text;
    box.append(p);
  }
  const b = document.createElement("button");
  b.type = "button";
  b.textContent = "Reload / Neu laden";
  b.addEventListener("click", reload);
  box.append(b);
  root.append(box);
}
