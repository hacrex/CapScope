'use strict';
// Use the same production instance, removed container and snapshot as crashes.sh.
const {chromium} = require('playwright-core');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');

async function check() {
  const env = process.env;
  const id = Number(env.CAPSCOPE_SNAPSHOT_ID);
  const browser = await chromium.launch({executablePath:env.CAPSCOPE_CHROME_PATH, headless:true});
  try {
    const page = await browser.newPage({acceptDownloads:true});
    page.setDefaultTimeout(10000);
    const errors = [];
    page.on('pageerror', e => { errors.push(e.message); console.error(e.stack); });
    const url = env.CAPSCOPE_TEST_URL + '/?tab=crashes#crash=' + id;
    await page.goto(url);
    await page.fill('#loginUser','admin');
    await page.fill('#loginPass',env.CAPSCOPE_AUTH_PASS);
    await page.press('#loginPass','Enter');
    const card = page.locator('.rec-replay');
    await card.waitFor();
    assert.equal(page.url(),url);
    assert.ok(await page.locator('.rec-assessment .rec-facts li').count());
    const boundary = card.locator('.rec-boundary[aria-current=step]');
    assert.equal(await boundary.count(),1);
    assert.match(await boundary.innerText(),/Exit 42/);
    assert.match(await card.locator('.rec-list').innerText(),/destroy/);
    const slider = card.locator('.rec-slider');
    const atDeath = Number(await slider.inputValue());
    assert.ok(atDeath > 0);
    const click = name => card.getByRole('button',{name, exact:true}).click();
    await page.locator('#featuresButton').click();
    await page.locator('#featuresDialog').getByRole('button',{name:'Close'}).click();
    await click('Previous');
    assert.equal(Number(await slider.inputValue()),atDeath - 1);
    await click('Next');
    assert.equal(Number(await slider.inputValue()),atDeath);
    await click('Logs');
    assert.match(await card.locator('.rec-list').innerText(),/final marker password=\[REDACTED\]/);
    assert.equal(await card.locator('.rec-event:not(.rec-boundary)').count(),0);
    await click('All');
    await slider.press('Home');
    assert.equal(await slider.inputValue(),'0');
    await click('Play');
    await page.waitForFunction(() => document.querySelector('.rec-slider').value !== '0');
    await click('Jump to incident');
    assert.equal(await boundary.count(),1);
    const [download] = await Promise.all([
      page.waitForEvent('download'), card.getByRole('link',{name:'Download JSON'}).click()
    ]);
    const raw = await fs.readFile(await download.path(),'utf8');
    assert.ok(!raw.includes('fixture-canary'));
    assert.equal(JSON.parse(raw).snapshot.id,id);
    await page.setViewportSize({width:390,height:844});
    const fits = await card.evaluate(el => {
      const box = el.getBoundingClientRect();
      return box.left >= 0 && box.right <= innerWidth && el.scrollWidth <= el.clientWidth + 1;
    });
    assert.ok(fits,'The replay card must fit a phone screen');
    await click('Previous');
    assert.equal(Number(await slider.inputValue()),atDeath - 1);
    // Existing snapshots still work if the recorder endpoint is unavailable.
    await page.route('**/api/snapshots/' + id + '/recorder',route => route.fulfill({status:503,body:'Unavailable'}));
    await page.reload();
    await page.locator('.incident .rec-note').waitFor();
    assert.match(await page.locator('.incident .logbox').innerText(),/final marker/);
    assert.deepEqual(errors,[]);
    console.log('Browser verified sign-in, replay, filters, download, phone layout and snapshot fallback');
  } finally {
    await browser.close();
  }
}

check().catch(error => { console.error(error); process.exitCode = 1; });
