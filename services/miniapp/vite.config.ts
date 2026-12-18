import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Static export served by backend-go (internal/httpapi) at /.
// The 3D scene (three.js) is a lazy chunk: the 2D player never
// pays for it until the user taps "3D room".
export default defineConfig({
  plugins: [react()],
  build: {
    outDir: "dist",
    chunkSizeWarningLimit: 700,
  },
});
