// Adapted from the MIT BFF template; see ../PROVENANCE.md.
// Bundle compiled TS rather than an HTML input (Bazel inputs are symlinked).
import sourcemaps from "rollup-plugin-sourcemaps";

export default {
  plugins: [sourcemaps()],
  build: {
    sourcemap: true,
    emptyOutDir: true,
    outDir: "dist_build",
    rollupOptions: { input: "main.js", output: { entryFileNames: "main.js" } },
  },
  logLevel: "warn",
};
