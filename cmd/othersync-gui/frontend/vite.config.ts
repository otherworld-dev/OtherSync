import { defineConfig, type Plugin } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import wails from "@wailsio/runtime/plugins/vite";
import thirdParty from "./third-party.json" with { type: "json" };

// Fails the build when a package ends up in the bundle without a licence
// notice: add it to third-party.json and run `go run ./tools/notices`.
function licenceNotices(): Plugin {
  return {
    name: "licence-notices",
    generateBundle(_options, bundle) {
      for (const chunk of Object.values(bundle)) {
        if (chunk.type !== "chunk") continue;
        for (const [id, module] of Object.entries(chunk.modules)) {
          const pkg = id.replaceAll("\\", "/").match(/.*\/node_modules\/((?:@[^/]+\/)?[^/]+)/)?.[1];
          if (pkg && module.renderedLength > 0 && !thirdParty.includes(pkg)) {
            this.error(`${pkg} is in the bundle but not in third-party.json`);
          }
        }
      }
    },
  };
}

// https://vitejs.dev/config/
export default defineConfig({
  server: {
    host: "127.0.0.1",
    port: Number(process.env.WAILS_VITE_PORT) || 9245,
    strictPort: true,
  },
  plugins: [svelte(), wails("./bindings"), licenceNotices()],
});
