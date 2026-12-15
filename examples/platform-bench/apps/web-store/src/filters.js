// Catalog filtering, sorting and category facet helpers.

export function categoryFacets(items) {
  const counts = new Map();
  for (const item of items ?? []) {
    const category = item.category || "uncategorized";
    counts.set(category, (counts.get(category) ?? 0) + 1);
  }
  return [...counts.entries()]
    .map(([category, count]) => ({ category, count }))
    .sort((a, b) => a.category.localeCompare(b.category));
}

export function filterAndSortItems(items, { query = "", category = "", sort = "sku" } = {}) {
  const needle = String(query || "").trim().toLowerCase();
  const list = (items ?? []).filter((item) => {
    if (category && item.category !== category) return false;
    if (!needle) return true;
    return `${item.name} ${item.sku} ${item.category}`.toLowerCase().includes(needle);
  });
  const sorted = [...list];
  if (sort === "price_asc") sorted.sort((a, b) => a.price_cents - b.price_cents);
  else if (sort === "price_desc") sorted.sort((a, b) => b.price_cents - a.price_cents);
  else if (sort === "name") sorted.sort((a, b) => a.name.localeCompare(b.name));
  else sorted.sort((a, b) => a.sku.localeCompare(b.sku));
  return sorted;
}

export function priceRange(items) {
  if (!items?.length) return { min: 0, max: 0 };
  const prices = items.map((item) => Number(item.price_cents ?? 0));
  return { min: Math.min(...prices), max: Math.max(...prices) };
}
