import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import path from "node:path";

// The console is embedded in the Go binary (internal/webui) and served under
// /admin/, with its files at /admin/assets/. A build writes straight into the
// embedded directory under fixed names, so Go needs no build step in CI and
// the server's `Cache-Control: no-cache` keeps a deployed page current.
const embedDir = path.resolve(import.meta.dirname, "../internal/webui/assets");
const backend = process.env.QUICK2API_BACKEND || "http://127.0.0.1:18082";

export default defineConfig(({ command }) => ({
  base: command === "build" ? "/admin/assets/" : "/",
  plugins: [react()],
  build: {
    outDir: embedDir,
    emptyOutDir: true,
    assetsDir: "",
    sourcemap: false,
    target: "es2020",
    modulePreload: { polyfill: false },
    cssCodeSplit: false,
    rollupOptions: {
      output: {
        entryFileNames: "app.js",
        chunkFileNames: "chunk-[name].js",
        assetFileNames: "[name][extname]",
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      "/admin": { target: backend, changeOrigin: true },
      "/healthz": { target: backend, changeOrigin: true },
    },
  },
}));
