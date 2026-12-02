export async function adminHealth(base) {
  const res = await fetch(`${base}/health`);
  return res.json();
}