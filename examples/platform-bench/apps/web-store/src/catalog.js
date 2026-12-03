export async function loadCatalog() {
  const res = await fetch("/api/storefront");
  const body = await res.json();
  return body.items ?? [];
}