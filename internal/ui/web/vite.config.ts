// defineConfig comes from vitest/config (a superset of vite's) so the `test`
// block below is type-checked. Vitest is a devDependency; the production build
// only ever reads the vite half of this config.
import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

export default defineConfig({
  base: "./",
  plugins: [react()],
  server: {
    proxy: {
      "/api": "http://127.0.0.1:8484",
    },
  },
  test: {
    // One global environment for every test file: the lib/* unit tests are
    // environment-agnostic and jsdom is a superset for their purposes, while
    // the render tests need a DOM. `globals: true` is what lets
    // @testing-library/react register its automatic per-test cleanup.
    environment: "jsdom",
    globals: true,
  },
});
