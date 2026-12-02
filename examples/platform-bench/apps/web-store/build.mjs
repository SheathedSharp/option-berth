#!/usr/bin/env node
// Build the storefront: hash the banner module and the page template, then
// write dist/app.<hash8>.js, dist/index.html and dist/manifest.json.
//
// OUT_DIR (or DIST_DIR) overrides the output directory; a relative value stays
// inside this app, so a per-worktree build never lands outside the checkout.

import { createHash } from "node:crypto";
import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const outDir = resolve(here, process.env.OUT_DIR || process.env.DIST_DIR || "dist");

const bannerPath = join(here, "src/banner.js");
const [bannerSource, template] = await Promise.all([
  readFile(bannerPath, "utf8"),
  readFile(join(here, "src/index.html"), "utf8"),
]);

// Importing the module reads the value the page will show; the hash covers the
// bytes, so the asset name changes even when only a comment changed.
const { STORE_BANNER } = await import(pathToFileURL(bannerPath).href);
const hash = createHash("sha256")
  .update(bannerSource)
  .update("\0")
  .update(template)
  .digest("hex")
  .slice(0, 8);
const bundle = `app.${hash}.js`;

await rm(outDir, { recursive: true, force: true });
await mkdir(outDir, { recursive: true });
await writeFile(join(outDir, bundle), bannerSource);
await writeFile(
  join(outDir, "index.html"),
  template.replaceAll("{{BUNDLE}}", bundle).replaceAll("{{BANNER}}", STORE_BANNER),
);
await writeFile(
  join(outDir, "manifest.json"),
  `${JSON.stringify({ service: "web-store", hash, banner: STORE_BANNER, bundle }, null, 2)}\n`,
);

console.log(`web-store built ${bundle} in ${outDir}`);
