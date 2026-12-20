// Side effect only; imported first in main.tsx, before uPlot reads navigator.language.
import { guardNavigatorLanguage } from "./locale";

guardNavigatorLanguage(typeof navigator === "undefined" ? undefined : navigator);
