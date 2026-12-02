#!/usr/bin/env node

import { mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const outDir = resolve(here, "dist");
const srcDir = join(here, "src");
const names = ["theme.js", "metrics.js", "orders.js", "health.js", "index.html"];

const parts = await Promise.all(names.map((name) => readFile(join(srcDir, name), "utf8")));
const { ADMIN_THEME } = await import(pathToFileURL(join(srcDir, "theme.js")).href);
const template = parts[names.indexOf("index.html")];
const jsBundle = [
  parts[names.indexOf("theme.js")],
  parts[names.indexOf("metrics.js")],
  parts[names.indexOf("orders.js")],
  parts[names.indexOf("health.js")],
].join("\n");

await rm(outDir, { recursive: true, force: true });
await mkdir(outDir, { recursive: true });
await writeFile(join(outDir, "bundle.js"), jsBundle, "utf8");
await writeFile(
  join(outDir, "index.html"),
  template.replace("{{THEME}}", ADMIN_THEME).replace("{{INLINE_CSS}}", "body{font-family:system-ui;margin:2rem}"),
  "utf8",
);
await writeFile(
  join(outDir, "manifest.json"),
  `${JSON.stringify({ app: "web-admin", theme: ADMIN_THEME, built_at: new Date().toISOString() }, null, 2)}\n`,
  "utf8",
);