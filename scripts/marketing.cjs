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
  for (const tab of ['dashboard','access','logs','metrics','crashes']) {
    await page.goto(app+'/?tab='+tab);
    await page.locator('#view-'+tab).waitFor();
    await page.waitForLoadState('networkidle',{timeout:2000}).catch(() => {});
    await page.screenshot({path:output(tab),animations:'disabled'});
  }
  await page.close();
}

async function preview(browser) {
  const page = await browser.newPage();
  await page.route('**/*', route => route.request().url().startsWith(site+'/') ? route.continue() : route.abort());
  for (const [width,scheme] of [[1440,'dark'],[390,'light']]) {
    await page.setViewportSize({width,height:900});
    await page.emulateMedia({colorScheme:scheme,reducedMotion:'reduce'});
    await page.goto(site);
    await page.screenshot({path:output('home-'+width)});
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  }
  await page.close();
}

(async () => {
  await fs.mkdir(out,{recursive:true});
  const browser = await chromium.launch({executablePath:process.env.CAPSCOPE_CHROME_PATH});
  try {
    await capture(browser);
    await preview(browser);
  } finally {
    await browser.close();
  }
})().catch(err => { console.error(err); process.exitCode=1; });
