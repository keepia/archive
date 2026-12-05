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
