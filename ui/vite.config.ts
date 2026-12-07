import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Relative base ensures zero 404s behind any reverse proxy or mount prefix (e.g. /_agent/).
export default defineConfig({
  base: "./",
  plugins: [react()],
  build: {
    outDir: "dist",
    emptyOutDir: true,
    sourcemap: false,
  },
  server: {
    proxy: {
      "/api": {
        target: "http://127.0.0.1:8080",
        changeOrigin: true,
      },
    },
  },
});
