// The keepia VitePress theme (keepia/design-system v0.2.0): the default theme
// without its Inter font, then the keepia tokens and IBM Plex, then our CSS.
import DefaultTheme from "vitepress/theme-without-fonts";
import "@keepia/design-system/theme/vitepress.css";
import "./custom.css";

export default DefaultTheme;
