export async function fetchDashboard(base) {
  const res = await fetch(`${base}/api/dashboard`);
  return res.json();
}