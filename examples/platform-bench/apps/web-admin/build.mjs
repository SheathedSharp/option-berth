#!/usr/bin/env node
// Build the admin console: hash the theme module and the page template, then
// write dist/admin.<hash8>.js, dist/index.html and dist/manifest.json.
//
// OUT_DIR (or DIST_DIR) overrides the output directory; a relative value stays
// inside this app, so a per-worktree build never lands outside the checkout.

import { createHash } from "node:crypto";
import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const outDir = resolve(here, process.env.OUT_DIR || process.env.DIST_DIR || "dist");

const themePath = join(here, "src/theme.js");
const [themeSource, template] = await Promise.all([
  readFile(themePath, "utf8"),
  readFile(join(here, "src/index.html"), "utf8"),
]);

const { ADMIN_THEME } = await import(pathToFileURL(themePath).href);
const hash = createHash("sha256")
  .update(themeSource)
  .update("\0")
  .update(template)
  .digest("hex")
  .slice(0, 8);
const bundle = `admin.${hash}.js`;

await rm(outDir, { recursive: true, force: true });
await mkdir(outDir, { recursive: true });
await writeFile(join(outDir, bundle), themeSource);
await writeFile(
  join(outDir, "index.html"),
  template.replaceAll("{{BUNDLE}}", bundle).replaceAll("{{THEME}}", ADMIN_THEME),
);
await writeFile(
  join(outDir, "manifest.json"),
  `${JSON.stringify({ service: "web-admin", hash, theme: ADMIN_THEME, bundle }, null, 2)}\n`,
);

console.log(`web-admin built ${bundle} in ${outDir}`);
