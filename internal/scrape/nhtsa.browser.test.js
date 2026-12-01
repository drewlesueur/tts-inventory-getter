// Run: node --test internal/scrape/nhtsa.browser.test.js
const {test}=require('node:test');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const {chromium}=require('playwright');
const {inspectResult,capture}=require('./nhtsa');
const VIN='1FMUK7DHXSGA27345';
const limitation=`<section><h4>What won't the license plate and VIN search show?</h4><ul><li>A safety recall that has already been repaired.</li><li>Some recently announced safety recalls.</li><li>Safety recalls more than 15 years old.</li><li>International vehicles and non-safety campaigns.</li></ul></section>`;
const fixture=(count=0)=>`<html><body><nav>Unrelated promotional content</nav><form><input id="ymm-vin-recalls-search-input" value="${VIN}"></form><section id="vin-results"><h2>2025 FORD EXPLORER</h2><p>VIN: ${VIN}</p><p>Recall data refreshed: October 13, 2026</p><p>${count} unrepaired recalls associated with this VIN</p>${Array.from({length:count},(_,i)=>`<details><summary>Recall ${i+1}</summary><p>NHTSA campaign number: 26V00000${i}</p><p>Summary: ${'Long recall description with readable wrapping. '.repeat(200)}</p><p>Safety risk: Potential loss of control.</p><p>Remedy: Contact your dealership for free repair.</p><p>Manufacturer recall number: AB${i}</p></details>`).join('')}</section>${limitation}</body></html>`;
test('rendered VIN evidence, expansion, print-only layout and PDFs',async()=>{
 const browser=await chromium.launch({headless:true});
 try {
  const page=await browser.newPage();
  for(const count of [0,2]) {
   await page.setContent(fixture(count));
   const state=await page.evaluate(inspectResult,VIN);assert.equal(state.count,count);
   const {pdf}=await capture(page,VIN,'2026-10-13T20:00:00Z');
   assert.equal(pdf.subarray(0,5).toString(),'%PDF-');assert.ok(pdf.length<20000000);
   fs.writeFileSync(`/tmp/nhtsa-fixture-${count}.pdf`,pdf);
   assert.equal(await page.locator('nav').isVisible(),false);
   assert.equal(await page.locator('#nhtsa-print-report').isVisible(),true);
   assert.ok((await page.locator('#nhtsa-print-report').innerText()).includes('Lookup timestamp: 2026-10-13T20:00:00Z'));
   assert.equal(await page.locator('#vin-results details:not([open])').count(),0);
   const overflow=await page.locator('#nhtsa-print-report').evaluate(el=>[...el.querySelectorAll('*')].some(n=>n.scrollWidth>n.clientWidth+2 && n.clientWidth>0));assert.equal(overflow,false);
   await page.screenshot({path:`/tmp/nhtsa-fixture-${count}.png`,fullPage:true});
   await page.emulateMedia({media:'screen'});assert.equal(await page.locator('nav').isVisible(),true);assert.equal(await page.locator('#nhtsa-print-report').isVisible(),false);
  }
  for(const html of [
   `<input id="ymm-vin-recalls-search-input" value="${VIN}"><section id="faq">If the vehicle has no unrepaired recalls, you will see 0 unrepaired recalls associated with this VIN.</section>`,
   fixture().replace(VIN,'1FMCU9GDXJUD24965').replaceAll(`<p>VIN: ${VIN}</p>`,'<p>VIN: 1FMCU9GDXJUD24965</p>'),
   fixture().replace('Recall data refreshed: October 13, 2026','Loading...'),
   fixture().replace('2025 FORD EXPLORER','Loading...'),
   fixture(1).replace('2025 FORD EXPLORER','Loading...'),
   fixture().replace('id="vin-results"','id="vin-results" style="display:none"')
  ]) {await page.setContent(html);assert.equal(await page.evaluate(inspectResult,VIN),null);}
  await page.setContent('<div id="js-teleport-results-vehicle"><div class="active-recalls"><p>An unknown error occurred.</p></div></div>');
  assert.equal((await page.evaluate(inspectResult,VIN)).error.code,'LOOKUP_FAILED');
  await page.setContent('<div id="js-teleport-results-vehicle"><h1>No recall information found</h1></div>');
  assert.equal((await page.evaluate(inspectResult,VIN)).error.code,'UNSUPPORTED_VIN');
  await page.setContent('<iframe src="about:blank#recaptcha/anchor" style="width:256px;height:60px"></iframe>');
  assert.equal(await page.evaluate(inspectResult,VIN),null);
  await page.setContent(fixture().replace('id="vin-results"','id="vin-information"').replace('<h2>2025 FORD EXPLORER</h2>','<figure><h1><small style="display:block">2025</small>FORD EXPLORER</h1></figure>'));
  assert.equal((await page.evaluate(inspectResult,VIN)).vehicle,'2025 FORD EXPLORER');
  await page.setContent('<h1>Access Denied</h1>');assert.equal((await page.evaluate(inspectResult,VIN)).error.code,'ACCESS_BLOCKED');
  await page.setContent('<div role="alert">Invalid VIN, unable to decode</div>');assert.equal((await page.evaluate(inspectResult,VIN)).error.code,'UNSUPPORTED_VIN');
  await page.setContent('<div role="alert">Service unavailable. Try again later.</div>');assert.equal((await page.evaluate(inspectResult,VIN)).error.code,'LOOKUP_FAILED');
  await page.setContent(fixture(2).replace('Remedy: Contact your dealership for free repair.',''));
  await assert.rejects(capture(page,VIN,'2026-10-13T20:00:00Z'),e=>e.code==='INCOMPLETE_RESULT');
  await page.setContent(fixture(1).replace('26V000000','missing campaign'));
  await assert.rejects(capture(page,VIN,'2026-10-13T20:00:00Z'),e=>e.code==='INCOMPLETE_RESULT');
 }finally{await browser.close()}
});
