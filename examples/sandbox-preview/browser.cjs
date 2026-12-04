// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

const fs = require('node:fs');
const assert = require('node:assert/strict');
const { chromium } = require(process.env.PREVIEW_PLAYWRIGHT);

(async () => {
  const chrome = await chromium.launch({
    executablePath: process.env.PREVIEW_CHROME,
    args: [
      '--host-resolver-rules=MAP *.preview.test 127.0.0.1, EXCLUDE localhost',
      '--no-proxy-server',
      '--ignore-certificate-errors-spki-list=' + process.env.PREVIEW_EDGE_SPKI,
    ],
  });
  try {
    const state = process.env.PREVIEW_BROWSER_STATE;
    const ctx = await chrome.newContext(fs.existsSync(state) ? { storageState: state } : {});
    const pages = [];
    for (const file of process.argv.slice(2)) {
      const { origin, token, workspace, pod } = JSON.parse(fs.readFileSync(file, 'utf8'));
      const page = await ctx.newPage();
      const hasSession = (await ctx.cookies(origin)).some(cookie => cookie.name === '__Host-sandbox-preview');
      if (process.env.PREVIEW_EXPECT_SESSION === '1') {
        assert.equal(hasSession, true, 'the original browser cookie should still be available');
      }
      await page.goto(origin + '/' + (hasSession ? '' : '?sandbox_preview_token=' + encodeURIComponent(token)));
      assert.equal(page.url(), origin + '/');
      assert.equal(await page.locator('h1').textContent(), workspace);
      await page.waitForFunction(
        identity => document.querySelector('#asset').textContent === identity &&
          document.querySelector('#socket').textContent === identity,
        workspace + '/' + pod,
      );
      const cookies = await ctx.cookies(origin);
      const preview = cookies.filter(cookie => cookie.name === '__Host-sandbox-preview');
      assert.equal(preview.length, 1);
      assert.equal(preview[0].domain, new URL(origin).hostname);
      assert.equal(preview[0].secure && preview[0].httpOnly, true);
      pages.push({ page, origin });
      console.log('Browser HTTPS, root asset, WebSocket, and host-only cookie passed for ' + workspace);
      if (hasSession) console.log('Reused the existing browser session for ' + workspace);
    }
    if (pages.length === 2) {
      const [first, second] = pages;
      assert.equal(await first.page.evaluate(async origin => {
        try {
          await fetch(origin + '/healthz', { credentials: 'include' });
          return false;
        } catch {
          return true;
        }
      }, second.origin), true);
      console.log('Cross-origin browser reads are blocked');
    }
    await ctx.storageState({ path: state });
  } finally {
    await chrome.close();
  }
})().catch(err => {
  // Keep Playwright call logs containing bootstrap URLs out of output.
  console.error('Browser check failed: ' + (err.message || String(err)).split('\n')[0].replace(/([?&]sandbox_preview_token=)[^\s"']+/g, '$1[redacted]'));
  process.exitCode = 1;
});
