// The pklnx VitePress theme (@pklnx/design-system): the default theme without
// its Inter font, then the pklnx Carbon tokens and IBM Plex, then our CSS.
import DefaultTheme from "vitepress/theme-without-fonts";
import "@pklnx/design-system/theme/vitepress.css";
import "./custom.css";

export default DefaultTheme;
