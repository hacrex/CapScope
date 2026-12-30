'use strict';

// The frames use the same reviewed captures as the website, so the time,
// sample values and service names stay consistent across the gallery.
const fs = require('node:fs/promises');
const path = require('node:path');
const slides = [
  ['replay','Replay a container’s <em>last minutes.</em>','Step through the logs, memory samples and runtime events that survived a redeploy.'],
  ['shop','Exit 137. <em>Was it memory?</em>','Docker recorded an OOM kill. The last sample was 490 MiB against a 512 MiB limit.'],
  ['blog-events','Same exit code. <em>Different evidence.</em>','The blog container received signal 9. Who sent it remains unknown.'],
  ['logs','Find the <em>last error.</em>','Search retained logs by app, severity, time range, full text or regular expression.'],
  ['access','What did <em>visitors see?</em>','Check proxy logs for changes in traffic, status codes and errors by path.']
];

module.exports = async (browser, out) => {
  const page = await browser.newPage({viewport:{width:1270,height:760}});
  const image = async file => 'data:image/png;base64,' + await fs.readFile('m-site/assets/'+file+'.png','base64');
  const logo = await image('ghost-192');
  for (const [i,[id,title,detail]] of slides.entries()) {
    const source = await image('screens/'+id);
    await page.setContent(`<!doctype html><html lang="en"><meta charset="utf-8">
      <style>
        * {box-sizing:border-box}
        body {margin:0;color:#f6f7fa;background:radial-gradient(ellipse at 78% 60%,#3b2919 0,transparent 68%),#0c0e13;
          font:22px Arial,sans-serif;width:1270px;height:760px;padding:30px 58px;display:flex;flex-direction:column}
        header {display:flex;align-items:center;gap:12px;font-weight:bold;font-size:27px;letter-spacing:-1px}
        header img {border-radius:10px}
        small {margin-left:auto;font:17px monospace;letter-spacing:1px;color:#c3c9d5}
        main {display:flex;flex:1;align-items:center;justify-content:center;flex-direction:column;gap:28px}
        h1 {font-size:55px;letter-spacing:-2.4px;line-height:1.02;margin:0 0 14px}
        em {color:#ffa62c;font-style:normal}
        section {width:100%}
        p {font-size:23px;margin:0;color:#cbd1dc;line-height:1.4}
        .screen {display:block;max-width:100%;max-height:488px;border-radius:13px;
          box-shadow:0 0 0 1px #ffffff36,0 18px 50px #0007}
        .intro main {flex-direction:row;gap:34px}
        .intro section {width:398px}
        .intro h1 {font-size:63px;letter-spacing:-3px;margin-bottom:26px}
        .intro .screen {width:722px;max-height:none}
        .intro p {font-size:24px;line-height:1.5;max-width:355px}
        .full main {gap:18px}
        .full .screen {max-height:516px}
        .full h1 {font-size:48px;margin-bottom:8px}
        .full section {text-align:center}
      </style>
      <body class="${!i?'intro':i>2?'full':''}">
        <header><img alt="" width="42" height="42" src="${logo}">CapScope
          <small>Synthetic demo &nbsp; / &nbsp; 0${i+1}</small></header>
        <main><section><h1>${title}</h1><p>${detail}</p></section>
          <img class="screen" alt="${id}" src="${source}"></main></body></html>`);
    await page.locator('.screen').evaluate(img => img.decode());
    const fits = await page.evaluate(() => document.body.scrollHeight <= 760 && document.body.scrollWidth <= 1270);
    if (!fits) throw Error('Slide overflow: '+id);
    await page.screenshot({path:path.join(out, '0'+(i+1)+'-'+id+'.png')});
  }
  await page.setViewportSize({width:240,height:240});
  await page.setContent(`<style>body{margin:0}</style><img width="240" height="240" src="${await image('icon-512')}">`);
  await page.locator('img').evaluate(img => img.decode());
  await page.screenshot({path:path.join(out,'capscope-logo.png')});
  await page.close();
};
