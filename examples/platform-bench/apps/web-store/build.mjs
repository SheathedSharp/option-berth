#!/usr/bin/env node

import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const outDir = resolve(here, "dist");
const srcDir = join(here, "src");
const names = ["banner.js", "catalog.js", "cart.js", "checkout.js", "styles.css", "index.html"];

const parts = await Promise.all(names.map((name) => readFile(join(srcDir, name), "utf8")));
const { STORE_BANNER } = await import(pathToFileURL(join(srcDir, "banner.js")).href);
const css = parts[names.indexOf("styles.css")];
const template = parts[names.indexOf("index.html")];
const jsBundle = [
  parts[names.indexOf("banner.js")],
  parts[names.indexOf("catalog.js")],
  parts[names.indexOf("cart.js")],
  parts[names.indexOf("checkout.js")],
].join("\n");

await rm(outDir, { recursive: true, force: true });
await mkdir(outDir, { recursive: true });
await writeFile(join(outDir, "bundle.js"), jsBundle, "utf8");
await writeFile(
  join(outDir, "index.html"),
  template.replace("{{BANNER}}", STORE_BANNER).replace("{{INLINE_CSS}}", css),
  "utf8",
);
await writeFile(
  join(outDir, "manifest.json"),
  `${JSON.stringify({ app: "web-store", banner: STORE_BANNER, built_at: new Date().toISOString() }, null, 2)}\n`,
  "utf8",
);