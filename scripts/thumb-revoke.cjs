// Revocation in a real browser (V21): bob loads a thumbnail in Chromium, ada
// makes the site owner-only, and bob's reload must be 404, never a cached
// image. Run by scripts/thumb-live.sh.
const { chromium } = require('playwright');

(async () => {
  const { API, SITE, BOB, ADA } = process.env;
  const url = `${API}/v1/sites/${SITE}/thumbnail`;
  const browser = await chromium.launch();
  try {
    const ctx = await browser.newContext({ extraHTTPHeaders: { Authorization: `Bearer ${BOB}` } });
    const page = await ctx.newPage();
    const first = await page.goto(url);
    const h = first.headers();
    console.log(`before revoke: ${first.status()} ${h['content-type']} cache-control=${h['cache-control']}`);
    const patch = await fetch(`${API}/v1/sites/${SITE}`, {
      method: 'PATCH',
      headers: { Authorization: `Bearer ${ADA}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ visibility: 'owner' }),
    });
    console.log(`PATCH visibility owner: ${patch.status}`);
    const reload = await page.reload();
    const again = await page.goto(url);
    console.log(`after revoke: reload ${reload.status()}, new load ${again.status()}`);
    process.exitCode = first.status() === 200 && reload.status() === 404 && again.status() === 404 ? 0 : 1;
  } finally {
    await browser.close();
  }
})();
