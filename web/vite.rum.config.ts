import { defineConfig } from "vite";

// Builds the browser monitoring script (web/rum) into a single IIFE that
// nex-server embeds and serves at /rum/nex-rum.js. Runs after the dashboard
// build, whose emptyOutDir would otherwise delete it.
export default defineConfig({
  publicDir: false,
  build: {
    outDir: "../internal/webui/dist/rum",
    emptyOutDir: true,
    sourcemap: false,
    minify: true,
    target: "es2020",
    lib: {
      entry: "rum/main.ts",
      formats: ["iife"],
      name: "nexRumBundle",
      fileName: () => "nex-rum.js",
    },
  },
});
