// First: takes the code and state of a sign-in's return from the address
// before any other code runs (pklnx/archivum#3, part 5).
import "./oauthCallback";
// Then the same for a device sign-in's request at /device/authorize (#184,
// part 3).
import "./deviceAuthorize";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "./index.css";
import { initTheme } from "./theme";
import { Root } from "./Root";
import { applySettings, prepare, storedSettings } from "./i18n";
import { showStartFailure, start } from "./start";

initTheme();

const container = document.getElementById("root")!;

start({
  load: () => prepare(storedSettings()),
  apply: () => applySettings(storedSettings()),
  render: () =>
    createRoot(container).render(
      <StrictMode>
        <Root />
      </StrictMode>,
    ),
  onFail: () => showStartFailure(container),
});
