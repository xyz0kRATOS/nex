// Entry point of nex-rum.js. Either
//   <script src="https://nex.example.com/rum/nex-rum.js" data-key="nexb_…" async></script>
// or load the script without data-key and call window.nexRum.init({ key: "nexb_…" }).

import { optionsFrom } from "./options";
import { start, type Options, type Rum } from "./rum";

const w = window;
const script = document.currentScript as HTMLScriptElement | null;
const defaultEndpoint = script?.src ? new URL("/v1/rum", script.src).href : undefined;
let rum: Rum | undefined;
let started = false;

const api = {
  version: "1",
  init(o: Options): void {
    if (started) return;
    started = true;
    rum = start(w, { ...o, endpoint: o.endpoint ?? defaultEndpoint });
  },
  captureError: (err: unknown) => rum?.captureError(err),
  flush: () => rum?.flush(),
  traceparent: () => rum?.traceparent(),
};
(w as unknown as { nexRum: typeof api }).nexRum = api;

const auto = optionsFrom(script);
if (auto) api.init(auto);
