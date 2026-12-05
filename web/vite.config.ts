import tailwindcss from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig, type Plugin } from "vite";

// The page's colours are plain hex; Tailwind's preflight still asks, in a feature query, whether
// color-mix() supports another colour space. That one query asks for oklab instead, which every
// browser with color-mix() supports, so the answer is the same.
function oklabSupportsQuery(): Plugin {
  return {
    name: "oklab-supports-query",
    generateBundle(_, bundle) {
      for (const file of Object.values(bundle)) {
        if (file.type === "asset" && file.fileName.endsWith(".css") && typeof file.source === "string") {
          file.source = file.source.replace(/color-mix\(in (?!oklab\b)[a-z]+, red, red\)/g, "color-mix(in oklab, red, red)");
        }
      }
    },
  };
}

// `npm run dev` passes /api to a coordinator's status listener on this machine.
export default defineConfig({
  plugins: [react(), tailwindcss(), oklabSupportsQuery()],
  base: "/",
  server: { proxy: { "/api": { target: "http://127.0.0.1:8538", changeOrigin: true } } },
});
