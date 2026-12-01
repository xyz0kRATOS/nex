import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

// The build lands in internal/webui/dist, which nex-server embeds.
// `npm run dev` proxies API calls to a server on localhost:8080.
export default defineConfig({
  plugins: [react()],
  build: {
    outDir: "../internal/webui/dist",
    emptyOutDir: true,
    sourcemap: false,
    chunkSizeWarningLimit: 600,
  },
  server: {
    proxy: {
      "/api": { target: "http://127.0.0.1:8080", changeOrigin: false },
    },
  },
  test: {
    environment: "node",
  },
});
