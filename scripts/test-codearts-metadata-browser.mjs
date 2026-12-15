// Exercise real file selection: DOM file-input restrictions are absent in Node-only tests.
// Run on the project's build host with its locked frontend dependencies and Chrome.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';
import { mkdtemp, mkdir, readFile, writeFile, rm, stat } from 'node:fs/promises';
import { dirname, extname, join, resolve, sep } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const project = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const reactRoot = join(project, 'react');
const require = createRequire(join(reactRoot, 'package.json'));
const { build } = await import(pathToFileURL(require.resolve('vite')).href);
const { default: react } = await import(pathToFileURL(require.resolve('@vitejs/plugin-react')).href);
const fixture = await mkdtemp(join(reactRoot, '.codearts-file-test-'));
const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
let chrome, server, socket;

try {
  await writeFile(join(fixture, 'index.html'), '<div id="root"></div><script type="module" src="/main.jsx"></script>');
  await writeFile(join(fixture, 'main.jsx'), `
import React, { useState } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from 'antd';
import CodeArtsMetadataTransfer from '../src/components/CodeArtsMetadataTransfer.jsx';
window.fixtureCalls = [];
window.fixtureCredentialChecks = [];
window.fixtureBehavior = 'success';
window.fixtureImported = 0;
const api = async (path, options) => {
  window.fixtureCalls.push(path);
  const body = JSON.parse(options.body);
  if (path === '/admin/accounts/import/preview/v2') {
    if ('credential_json' in body) throw new Error('credential text entered metadata route');
    return { version: 2, mode: 'metadata', credentials_included: false,
      results: body.document.accounts.map(item => ({ provider: 'codearts', source_account_id: item.source_account_id, status: 'ready' })) };
  }
  if (!['/admin/providers/codearts/accounts/import/preview', '/admin/providers/codearts/accounts/import'].includes(path)) throw new Error('unexpected fixture operation');
  const account = JSON.parse(body.credential_json);
  window.fixtureCredentialChecks.push({ onlyRawField: Object.keys(body).length === 1 && Object.hasOwn(body, 'credential_json'),
    originalText: body.credential_json === JSON.stringify(account, null, 2), correctProvider: account.provider === 'codearts' });
  if (path.endsWith('/preview')) {
    if (window.fixtureBehavior === 'preview-error') throw Object.assign(new Error('DUMMY_ACCESS_PRIVATE'), { status: 400, code: 'codearts_import_expired' });
    if (window.fixtureBehavior === 'incomplete-preview') return { provider: 'codearts', mode: 'credentials', secret: 'DUMMY_ACCESS_PRIVATE' };
    return { provider: 'codearts', format: 'agent2api-account', mode: 'credentials', label: 'SOURCE_LABEL_PRIVATE',
      expires_at: '2030-01-01T00:00:00Z', enabled: false, requires_verification: true, secret: 'DUMMY_REFRESH_PRIVATE' };
  }
  if (window.fixtureBehavior === 'import-error') throw Object.assign(new Error('DUMMY_ACCESS_PRIVATE'), { status: 400, code: 'codearts_login_invalid' });
  if (window.fixtureBehavior === 'import-unknown') throw new Error('DUMMY_REFRESH_PRIVATE');
  if (window.fixtureBehavior === 'incomplete-import') return { provider: 'codearts', mode: 'credentials', status: 'success', enabled: false, secret: 'DUMMY_DPOP_PRIVATE' };
  return { provider: 'codearts', mode: 'credentials', status: 'success', account_id: 'ca_fixture_imported', enabled: false,
    requires_authorization: false, model_refresh_pending: window.fixtureBehavior !== 'no-pending', token: 'DUMMY_ACCESS_PRIVATE' };
};
function Fixture() {
  const [open, setOpen] = useState(true);
  return <App><div id="page-sentinel">Account management remains mounted</div>
    {open ? <CodeArtsMetadataTransfer api={api} mode="import" onClose={() => setOpen(false)} onImported={() => { window.fixtureImported++; }} /> : <button id="reopen" onClick={() => setOpen(true)}>Reopen</button>}
  </App>;
}
createRoot(document.getElementById('root')).render(<Fixture />);
`);
  await build({ configFile: false, root: fixture, plugins: [react()], logLevel: 'error',
    build: { outDir: join(fixture, 'dist'), emptyOutDir: true } });
  const dist = join(fixture, 'dist');
  server = createServer(async (request, response) => {
    try {
      const path = resolve(dist, '.' + new URL(request.url, 'http://localhost').pathname);
      assert.ok(path === dist || path.startsWith(dist + sep));
      const file = (await stat(path)).isDirectory() ? join(path, 'index.html') : path;
      response.setHeader('Content-Type', ({ '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css' })[extname(file)] || 'application/octet-stream');
      response.end(await readFile(file));
    } catch { response.writeHead(404).end(); }
  });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const profile = join(fixture, 'chrome'); await mkdir(profile);
  chrome = spawn(process.env.CHROME_BIN || 'google-chrome', ['--headless=new', '--no-sandbox', '--disable-gpu',
    '--disable-dev-shm-usage', '--disable-background-networking', '--disable-extensions', '--no-first-run',
    '--no-default-browser-check', '--remote-debugging-port=0', '--user-data-dir=' + profile, 'about:blank'], { stdio: 'ignore' });
  const waitFor = async (check, label) => {
    const deadline = Date.now() + 15000;
    while (Date.now() < deadline) { if (await check()) return; await pause(50); }
    throw new Error('Timed out: ' + label);
  };
  let port;
  await waitFor(async () => {
    try { port = (await readFile(join(profile, 'DevToolsActivePort'), 'utf8')).split('\n')[0]; return !!port; }
    catch { return false; }
  }, 'Chrome startup');
  const target = await (await fetch('http://127.0.0.1:' + port + '/json/new?about:blank', { method: 'PUT' })).json();
  socket = new WebSocket(target.webSocketDebuggerUrl);
  await new Promise((resolve, reject) => { socket.onopen = resolve; socket.onerror = reject; });
  let sequence = 0;
  const pending = new Map(), exceptions = [];
  socket.onmessage = event => {
    const message = JSON.parse(event.data);
    if (message.id) {
      const waiter = pending.get(message.id); if (!waiter) return;
      pending.delete(message.id); clearTimeout(waiter.timeout);
      if (message.error) waiter.reject(new Error(message.error.message)); else waiter.resolve(message.result);
    } else if (message.method === 'Runtime.exceptionThrown') {
      exceptions.push(message.params.exceptionDetails.exception?.description || message.params.exceptionDetails.text);
    }
  };
  const cdp = (method, params = {}) => new Promise((resolve, reject) => {
    const id = ++sequence;
    const timeout = setTimeout(() => { pending.delete(id); reject(new Error('CDP timeout: ' + method)); }, 15000);
    pending.set(id, { resolve, reject, timeout }); socket.send(JSON.stringify({ id, method, params }));
  });
  const evaluate = async expression => {
    const result = await cdp('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true });
    assert.ok(!result.exceptionDetails, result.exceptionDetails?.text);
    return result.result.value;
  };
  await cdp('Runtime.enable'); await cdp('Page.enable');
  await cdp('Page.navigate', { url: 'http://127.0.0.1:' + server.address().port + '/' });
  const input = 'input[type="file"]';
  await waitFor(() => evaluate(`!!document.querySelector(${JSON.stringify(input)})`), 'import dialog');
  const selectFile = async name => {
    const { root } = await cdp('DOM.getDocument');
    const { nodeId } = await cdp('DOM.querySelector', { nodeId: root.nodeId, selector: input });
    assert.ok(nodeId, 'File chooser must remain mounted');
    await cdp('DOM.setFileInputFiles', { nodeId, files: [join(fixture, name)] });
    await pause(150);
  };
  const metadata = { format: 'workbuddy2api-accounts', version: 2, mode: 'metadata',
    accounts: [{ provider: 'codearts', source_account_id: 'ca_fixture', label: 'Synthetic account', region: 'cn', groups: [], manual_models: [] }] };
  await writeFile(join(fixture, 'valid.json'), JSON.stringify(metadata));
  await writeFile(join(fixture, 'invalid.json'), '{invalid-json');
  await writeFile(join(fixture, 'unrelated.json'), JSON.stringify({ fake_secret: 'SYNTHETIC_SECRET_MUST_NOT_RENDER' }));
  await writeFile(join(fixture, 'oversize.json'), Buffer.alloc(16 * 1024 * 1024 + 1, 32));

  const agent = { format: 'agent2api-account', provider: 'codearts', id: 'SOURCE_ID_PRIVATE', label: 'SOURCE_LABEL_PRIVATE',
    credentials: { access_token: 'DUMMY_ACCESS_PRIVATE', refresh_token: 'DUMMY_REFRESH_PRIVATE', dpop_key: 'DUMMY_DPOP_PRIVATE' },
    enabled: true, models: ['source-model'], groups: ['source-group'], proxy: 'DUMMY_PROXY_PRIVATE' };
  await writeFile(join(fixture, 'SOURCE_LABEL_PRIVATE.json'), JSON.stringify(agent, null, 2));
  await writeFile(join(fixture, 'credential-oversize.json'), JSON.stringify({ ...agent, padding: 'a'.repeat(1024 * 1024) }));
  await writeFile(join(fixture, 'metadata-large.json'), JSON.stringify({ ...metadata, padding: 'a'.repeat(1024 * 1024) }));
  await selectFile('valid.json');
  if (process.env.EXPECT_FILE_INPUT_BUG === '1') {
    await waitFor(async () => exceptions.some(value => /InvalidStateError|filename|file input/i.test(value)), 'original DOM exception');
    assert.ok(!await evaluate('!!document.querySelector("#page-sentinel")'), 'Original exception should reproduce the blank page');
    console.log('PASS reproduced original file-selection InvalidStateError and blank page');
  } else {
    await waitFor(() => evaluate('document.body.textContent.includes("valid.json")'), 'valid metadata filename');
    for (const name of ['invalid.json', 'invalid.json', 'unrelated.json', 'oversize.json']) {
      await selectFile(name);
      const expected = name === 'oversize.json' ? '元数据文件不能超过 16 MiB。' : '无法读取码道账号文件';
      await waitFor(() => evaluate(`document.body.textContent.includes(${JSON.stringify(expected)})`), 'specific validation error');
      assert.equal(await evaluate(`Array.from(document.querySelectorAll('button')).find(button => button.textContent.includes('只读预览')).disabled`), true);
      assert.ok(await evaluate('!!document.querySelector("#page-sentinel")'));
      assert.equal(await evaluate('document.body.textContent.includes("SYNTHETIC_SECRET_MUST_NOT_RENDER")'), false);
    }
    await selectFile('valid.json');
    await waitFor(() => evaluate('document.body.textContent.includes("valid.json")'), 'valid reselection');
    assert.equal(await evaluate(`document.querySelector(${JSON.stringify(input)}).value`), '');
    assert.deepEqual(await evaluate('window.fixtureCalls'), [], 'File selection and validation must not send requests');
    await evaluate(`Array.from(document.querySelectorAll('button')).find(button => button.textContent.includes('只读预览')).click()`);
    await waitFor(() => evaluate('document.body.textContent.includes("可导入")'), 'metadata preview');
    assert.deepEqual(await evaluate('window.fixtureCalls'), ['/admin/accounts/import/preview/v2']);
    await evaluate(`Array.from(document.querySelectorAll('button')).find(button => button.textContent.replace(/\\s/g, '') === '关闭').click()`);
    await waitFor(() => evaluate('!!document.querySelector("#reopen")'), 'close without losing parent');
    await evaluate('document.querySelector("#reopen").click()');
    await waitFor(() => evaluate(`!!document.querySelector(${JSON.stringify(input)})`), 'reopened import dialog');
    await selectFile('valid.json');
    await waitFor(() => evaluate('document.body.textContent.includes("valid.json")'), 'selection after reopen');

    const textContains = text => evaluate(`document.body.textContent.includes(${JSON.stringify(text)})`);
    const exactButton = text => `Array.from(document.querySelectorAll('button')).find(button => button.textContent.replace(/\\s/g, '') === ${JSON.stringify(text.replace(/\s/g, ''))})`;
    const clickButton = text => evaluate(`${exactButton(text)}.click()`);
    const assertPrivateAbsent = async () => {
      assert.equal(await evaluate(`['SOURCE_LABEL_PRIVATE','SOURCE_ID_PRIVATE','DUMMY_ACCESS_PRIVATE','DUMMY_REFRESH_PRIVATE','DUMMY_DPOP_PRIVATE','DUMMY_PROXY_PRIVATE'].some(marker => document.body.textContent.includes(marker) || Array.from(document.querySelectorAll('input,textarea')).some(input => input.value.includes(marker)))`), false, 'Credential text and source identity must never render');
      assert.equal(await evaluate('localStorage.length + sessionStorage.length'), 0, 'No credential persistence');
      assert.ok(await evaluate('!!document.querySelector("#page-sentinel")'));
    };
    const reopen = async () => {
      await clickButton('关闭');
      await waitFor(() => evaluate('!!document.querySelector("#reopen")'), 'closed import');
      await evaluate('document.querySelector("#reopen").click()');
      await waitFor(() => evaluate(`!!document.querySelector(${JSON.stringify(input)})`), 'reopened import');
    };
    const selectAgent = async () => {
      await selectFile('SOURCE_LABEL_PRIVATE.json');
      await waitFor(() => textContains('已识别 Agent2API 码道完整账号文件'), 'credential classification');
      await assertPrivateAbsent();
    };
    const previewAgent = async () => {
      await clickButton('离线预览完整账号');
      await waitFor(() => textContains('离线预览完成，华为身份尚未校验'), 'offline credential preview');
      await assertPrivateAbsent();
    };
    const confirmAgent = async () => {
      await clickButton('核验并导入账号');
      await waitFor(() => textContains('核验并导入码道完整账号'), 'credential confirmation');
      assert.ok(await textContains('将请求华为校验账号身份'));
      assert.ok(await textContains('建议先停用来源'));
      await clickButton('确认请求华为并导入');
    };
    // A metadata document may exceed the credential limit without changing its route.
    await selectFile('metadata-large.json');
    await waitFor(() => textContains('metadata-large.json'), 'metadata keeps 16 MiB limit');
    await selectFile('credential-oversize.json');
    await waitFor(() => textContains('Agent2API 完整账号文件不能超过 1 MiB'), 'credential size limit');
    assert.equal(await evaluate(`${exactButton('只读预览')}.disabled`), true);
    // Switching kinds discards the previous raw credential and its preview.
    const beforeSwitch = await evaluate('window.fixtureCalls.length');
    await selectAgent();
    assert.equal(await evaluate('window.fixtureCalls.length'), beforeSwitch, 'Selecting credentials is offline');
    await previewAgent();
    await selectFile('valid.json');
    await waitFor(() => textContains('valid.json'), 'switch credential to metadata');
    assert.equal(await textContains('离线预览完成，华为身份尚未校验'), false);
    await clickButton('只读预览');
    await waitFor(() => textContains('可导入'), 'metadata route after credential switch');
    assert.equal(await evaluate('window.fixtureCalls.at(-1)'), '/admin/accounts/import/preview/v2');
    await reopen();
    await selectAgent();
    await evaluate("window.fixtureBehavior = 'preview-error'");
    await clickButton('离线预览完整账号');
    await waitFor(() => textContains('账号凭据已过期'), 'safe credential preview error');
    await assertPrivateAbsent();
    await evaluate("window.fixtureBehavior = 'incomplete-preview'");
    await selectAgent();
    await clickButton('离线预览完整账号');
    await waitFor(() => textContains('未收到完整的离线预览回执'), 'incomplete preview is not importable');
    assert.equal(await textContains('核验并导入账号'), false);
    await evaluate("window.fixtureBehavior = 'success'");
    await selectAgent();
    await previewAgent();
    const beforeConfirm = await evaluate("window.fixtureCalls.filter(path => path === '/admin/providers/codearts/accounts/import').length");
    await clickButton('核验并导入账号');
    await waitFor(() => textContains('核验并导入码道完整账号'), 'confirmation does not send by itself');
    assert.equal(await evaluate("window.fixtureCalls.filter(path => path === '/admin/providers/codearts/accounts/import').length"), beforeConfirm);
    await clickButton('取消');
    await waitFor(() => evaluate("!document.querySelector('.ant-modal-confirm')"), 'cancelled confirmation is removed');
    assert.equal(await evaluate("window.fixtureCalls.filter(path => path === '/admin/providers/codearts/accounts/import').length"), beforeConfirm);
    await confirmAgent();
    await waitFor(() => textContains('目标账号：'), 'credential import receipt');
    assert.ok(await textContains('ca_fixture_imported'));
    assert.ok(await textContains('自动目录尚未就绪，请在账号详情手动刷新模型'));
    assert.equal(await evaluate("window.fixtureCalls.filter(path => path === '/admin/providers/codearts/accounts/import').length"), beforeConfirm + 1);
    await assertPrivateAbsent();
    for (const [behavior, expected] of [['import-error', '华为身份校验未通过'], ['import-unknown', '导入请求未能确认完成'], ['incomplete-import', '导入回执不完整']]) {
      await reopen();
      await evaluate("window.fixtureBehavior = 'success'");
      await selectAgent();
      await previewAgent();
      await evaluate(`window.fixtureBehavior = ${JSON.stringify(behavior)}`);
      const count = await evaluate("window.fixtureCalls.length");
      await confirmAgent();
      await waitFor(() => textContains(expected), 'safe import failure');
      assert.equal(await evaluate(`${exactButton('已提交，请先核对列表')}.disabled`), true);
      await pause(250);
      assert.equal(await evaluate('window.fixtureCalls.length'), count + 1, 'Uncertain imports never retry automatically');
      await assertPrivateAbsent();
    }
    // A successful automatic model refresh does not claim pending work.
    await reopen();
    await evaluate("window.fixtureBehavior = 'success'");
    await selectAgent();
    await previewAgent();
    await evaluate("window.fixtureBehavior = 'no-pending'");
    await confirmAgent();
    await waitFor(() => textContains('目标账号：'), 'import with ready model directory');
    assert.equal(await textContains('自动目录尚未就绪，请在账号详情手动刷新模型'), false);
    await assertPrivateAbsent();
    assert.ok((await evaluate('window.fixtureCredentialChecks')).every(row => row.onlyRawField && row.originalText && row.correctProvider));
    await reopen();
    await selectFile('valid.json');
    await waitFor(() => textContains('valid.json'), 'metadata remains usable after credential import');
    assert.deepEqual(exceptions, [], 'No unhandled browser exceptions');
    console.log('PASS metadata regression and Agent2API credential detection, offline preview, explicit import, safe errors, kind switching, limits and secret non-disclosure');

  }
} finally {
  socket?.close();
  const running = () => chrome && chrome.exitCode === null && chrome.signalCode === null;
  if (running()) {
    const exited = new Promise(resolve => chrome.once('exit', resolve));
    chrome.kill('SIGTERM');
    await Promise.race([exited, pause(3000)]);
    if (running()) { chrome.kill('SIGKILL'); await exited; }
  }
  if (server) { server.closeAllConnections(); await new Promise(resolve => server.close(resolve)); }
  await rm(fixture, { recursive: true, force: true });
}
