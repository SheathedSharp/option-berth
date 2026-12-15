// Catalog rendering helpers used by the storefront page.

export async function loadCatalog() {
  const res = await fetch("/api/storefront");
  const body = await res.json();
  return body.items ?? [];
}

export function renderCatalog(container, items, onAdd) {
  if (!container) return;
  container.textContent = "";
  if (!items.length) {
    const empty = document.createElement("p");
    empty.className = "empty";
    empty.textContent = "No products match the current filters.";
    container.appendChild(empty);
    return;
  }
  const list = document.createElement("ul");
  list.className = "catalog-list";
  for (const item of items) {
    const row = document.createElement("li");
    row.className = "catalog-item";
    row.dataset.sku = item.sku;
    const title = document.createElement("strong");
    title.textContent = item.name;
    const meta = document.createElement("span");
    meta.className = "catalog-meta";
    meta.textContent = `${item.category} · ${formatCurrency(item.price_cents, item.currency)}`;
    const button = document.createElement("button");
    button.type = "button";
    button.textContent = "Add to cart";
    button.addEventListener("click", () => onAdd?.(item));
    row.append(title, meta, button);
    list.appendChild(row);
  }
  container.appendChild(list);
}

export function renderFacets(container, facets, activeCategory, onSelect) {
  if (!container) return;
  container.textContent = "";
  const all = document.createElement("button");
  all.type = "button";
  all.textContent = `All (${facets.reduce((sum, facet) => sum + facet.count, 0)})`;
  all.className = activeCategory === "" ? "facet active" : "facet";
  all.addEventListener("click", () => onSelect?.(""));
  container.appendChild(all);
  for (const facet of facets) {
    const button = document.createElement("button");
    button.type = "button";
    button.className = facet.category === activeCategory ? "facet active" : "facet";
    button.textContent = `${facet.category} (${facet.count})`;
    button.addEventListener("click", () => onSelect?.(facet.category));
    container.appendChild(button);
  }
}
