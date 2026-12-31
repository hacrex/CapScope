'use strict';

// Use only the disposable database from cmd/seed-demo. No live Docker data.
const {chromium} = require('playwright-core');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');
const out = process.argv[2];
const app = 'http://127.0.0.1:18080';
const site = 'http://127.0.0.1:18081';
const output = name => path.join(out, name + '.png');

async function capture(browser) {
  const page = await browser.newPage({
    colorScheme:'dark', timezoneId:'UTC', deviceScaleFactor:1.5,
    viewport:{width:1120,height:900}
  });
  page.setDefaultTimeout(10000);
  for (const [id, name, code] of [[1,'shop','oom'], [2,'blog','signal']]) {
    const data = await (await page.request.get(app+'/api/snapshots/'+id+'/recorder')).json();
    assert.equal(data.snapshot.app, name);
    assert.equal(data.snapshot.exit_code, 137);
    assert.equal(data.explanation.code, code);
    await page.goto(app+'/?tab=crashes#crash='+id);
    const replay = page.locator('.rec-replay');
    await replay.waitFor();
    await page.locator('.rec-assessment').screenshot({path:output(name),animations:'disabled'});
    if (id === 1) {
      await replay.screenshot({path:output('replay'),animations:'disabled'});
      await page.locator('.incident .card').screenshot({path:output('memory'),animations:'disabled'});
    }
    await replay.getByRole('button',{name:'Lifecycle',exact:true}).click();
    await replay.screenshot({path:output(name+'-events'),animations:'disabled'});
  }
  await page.setViewportSize({width:1320,height:770});
  for (const tab of ['access','logs','metrics']) {
    const samples = tab === 'metrics' ? page.waitForResponse(r=>r.url().includes('/api/metrics')) : null;
    await page.goto(app+'/?tab='+tab);
    if (samples) await (await samples).finished();
    await page.evaluate(() => new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done))));
    await page.locator('#view-'+tab).waitFor();
    if (tab === 'logs') await page.getByText(/slow query/).first().waitFor();
    if (tab === 'access') await page.locator('#atotals').getByText('Requests').waitFor();
    await page.mouse.move(0,0);
    await page.screenshot({path:output(tab),animations:'disabled'});
  }
  await page.close();
}

async function preview(browser) {
  const page = await browser.newPage({permissions:['clipboard-read','clipboard-write']});
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  page.setDefaultTimeout(6000);
  await page.route('**/*', route => route.request().url().startsWith(site+'/') ? route.continue() : route.abort());
  const fits = async () => assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
    'Page overflow at '+page.viewportSize().width);
  for (const [width,scheme] of [[1440,'dark'],[390,'light'],[1024,'light'],[320,'dark']]) {
    await page.setViewportSize({width,height:900});
    await page.emulateMedia({colorScheme:scheme,reducedMotion:'reduce'});
    await page.goto(site);
    await page.evaluate(() => localStorage.removeItem('capscope-theme'));
    await page.locator('a[href="playground.html"]').first().click();
    await fits();
    assert.equal(await page.innerText('#finding'),'Out of memory confirmed');
    await page.screenshot({path:output('playground-'+width),fullPage:true});
    const toggle = page.locator('[data-theme-toggle]');
    const checkTheme = async mode => {
      const light = mode === 'light';
      const target = light ? 'Dark' : 'Light';
      assert.equal(await page.locator('html').getAttribute('data-theme'),mode);
      assert.equal((await toggle.innerText()).trim(),target+' mode');
      assert.equal(await toggle.getAttribute('aria-label'),'Switch to '+target.toLowerCase()+' mode');
      assert.equal(await toggle.locator('svg:visible').count(),1);
      assert.ok((await toggle.boundingBox()).height >= 44);
      assert.equal(await page.locator('body').evaluate(b => getComputedStyle(b).backgroundColor),
        light ? 'rgb(255, 255, 255)' : 'rgb(8, 9, 12)');
      await fits();
    };
    await checkTheme(scheme);
    const other = scheme === 'dark' ? 'light' : 'dark';
    await toggle.click();
    await checkTheme(other);
    await page.reload();
    await checkTheme(other);
    await toggle.press('Space');
    await checkTheme(scheme);
    await page.click('#play');
    await page.click('#play');
    assert.equal(await page.innerText('#play'),'Play');
    await page.click('#end');
    assert.match(await page.innerText('#memory'),/490/);
    await page.click('[data-case="blog"]');
    await page.click('#events button:first-child');
    assert.match(await page.innerText('#why'),/No cause confirmed/);
    await page.locator('#seek').press('End');
    assert.equal(await page.innerText('#finding'),'SIGKILL recorded');
    assert.match(await page.innerText('#memory'),/90 /);
    const download = page.waitForEvent('download');
    await page.click('#save');
    const sample = JSON.parse(await fs.readFile(await (await download).path(),'utf8'));
    assert.equal(sample.synthetic,true);
    assert.equal(sample.image,'blog:2.1');
    await fits();
    await page.goto(site);
    await page.evaluate(() => Promise.all(Array.from(document.querySelectorAll('img[src]'), img => img.decode())));
    await page.screenshot({path:output('home-'+width),fullPage:true});
    await fits();
    if (width < 860) await page.locator('[data-nav-toggle]').click();
    await page.getByRole('link',{name:'Screenshots',exact:true}).click();
    if (width < 860) assert.equal(await page.locator('[data-nav-toggle]').getAttribute('aria-expanded'),'false');
    for (const view of await page.locator('[data-view]').all()) {
      await view.click();
      assert.equal(await page.locator('[data-view][aria-current]').count(),1);
      const source = await page.locator('#story-image').getAttribute('src');
      assert.equal(new URL(source,site).pathname, '/'+await view.getAttribute('href'));
      await page.locator('#story-image').evaluate(img => img.decode());
      await fits();
    }
    await page.locator('#story-zoom').focus();
    await page.keyboard.press('Enter');
    await page.locator('#viewer[open]').waitFor();
    await page.locator('#full-image').evaluate(img => img.decode());
    await page.keyboard.press('Escape');
    await page.locator('#viewer').waitFor({state:'hidden'});
  }
  await page.locator('[data-copy]').click();
  assert.match(await page.evaluate(() => navigator.clipboard.readText()),/make demo/);
  await page.locator('[data-nav-toggle]').click();
  await page.locator('[data-theme-toggle]').click();
  await page.reload();
  assert.equal(await page.locator('html').getAttribute('data-theme'),'light');
  assert.deepEqual(errors,[]);
  await page.close();
}

(async () => {
  await fs.mkdir(out,{recursive:true});
  const browser = await chromium.launch({executablePath:process.env.CAPSCOPE_CHROME_PATH});
  try {
    await capture(browser);
    await require('./product-hunt.cjs')(browser,out);
    await preview(browser);
  } finally {
    await browser.close();
  }
})().catch(err => { console.error(err); process.exitCode=1; });
