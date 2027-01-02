#!/usr/bin/env node
// Lever Browser Worker
//
// Go Browser Manager 通过 JSON-lines stdio 协议驱动本 Worker，Worker 用
// playwright-core 管理浏览器生命周期。协议见同目录 README.md。
//
// 约定：
//   stdin   一行一个请求  {id, method, params}
//   stdout  一行一个响应  {id, ok, result|error} 或一行一个事件 {event, ...}
//   stderr  只打日志，绝不写协议数据
//
// playwright-core 由 Go 解压到本目录 node_modules/ 下，用 createRequire
// 从本文件所在目录解析，不依赖全局安装。

import { createRequire } from 'node:module';
import { createInterface } from 'node:readline';
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';

const WORKER_NAME = 'lever-browser-worker';
const WORKER_VERSION = 1;
const CLOSE_TIMEOUT_MS = 5000;
const NAV_TIMEOUT_MS = 30000;

// ---------------------------------------------------------------------------
// 日志与协议输出
// ---------------------------------------------------------------------------

function log(...args) {
  try {
    process.stderr.write(`[lever-browser-worker] ${args.map(String).join(' ')}\n`);
  } catch {
    // stderr 不可用时静默，绝不影响协议通道
  }
}

let stdoutBroken = false;
function send(obj) {
  if (stdoutBroken) return;
  let line;
  try {
    line = JSON.stringify(obj);
  } catch (err) {
    log('failed to serialize outgoing message:', err && err.message);
    return;
  }
  try {
    process.stdout.write(line + '\n');
  } catch (err) {
    stdoutBroken = true;
    log('stdout write failed:', err && err.message);
  }
}

function sendResult(id, result) {
  send({ id, ok: true, result: result === undefined ? null : result });
}

function sendError(id, code, message) {
  send({ id, ok: false, error: { code, message: String(message == null ? code : message) } });
}

function sendEvent(event, fields) {
  send({ event, ...(fields || {}) });
}

// ---------------------------------------------------------------------------
// playwright-core 加载（失败不崩进程，ping 仍可应答）
// ---------------------------------------------------------------------------

let chromium = null;
let playwrightCoreVersion = 'unknown';
let playwrightLoadError = null;

try {
  const require = createRequire(import.meta.url);
  const pw = require('playwright-core');
  chromium = pw.chromium;
  try {
    // 不走 exports 子路径，直接读包目录下的 package.json，最稳。
    const entry = require.resolve('playwright-core');
    const pkgPath = path.join(path.dirname(entry), 'package.json');
    const pkg = JSON.parse(fs.readFileSync(pkgPath, 'utf8'));
    if (pkg && typeof pkg.version === 'string' && pkg.version) {
      playwrightCoreVersion = pkg.version;
    }
  } catch {
    try {
      const pkg = require('playwright-core/package.json');
      if (pkg && typeof pkg.version === 'string' && pkg.version) {
        playwrightCoreVersion = pkg.version;
      }
    } catch {
      // 版本保持 unknown
    }
  }
} catch (err) {
  playwrightLoadError = err;
  log('playwright-core load failed:', err && err.message);
}

function requirePlaywright() {
  if (!chromium) {
    const detail = playwrightLoadError ? `: ${truncate(playwrightLoadError.message, 500)}` : '';
    throw codedError('playwright_unavailable', `playwright-core is not available${detail}`);
  }
  return chromium;
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

function codedError(code, message) {
  const err = new Error(message);
  err.code = code;
  return err;
}

function truncate(str, max) {
  const s = String(str == null ? '' : str);
  return s.length > max ? s.slice(0, max) : s;
}

function errMessage(err) {
  if (!err) return 'unknown error';
  return err.message ? String(err.message) : String(err);
}

// 给一个 Promise 加超时兜底。超时只放弃等待，不 kill 任何进程：
// 底层 close 仍在后台继续，调用方按有序关闭流程往下走。
async function withTimeout(promise, ms, label) {
  let timer = null;
  try {
    return await Promise.race([
      promise,
      new Promise((resolve) => {
        timer = setTimeout(() => {
          log(`${label} timed out after ${ms}ms, continuing`);
          resolve(undefined);
        }, ms);
        if (timer.unref) timer.unref();
      }),
    ]);
  } finally {
    if (timer) clearTimeout(timer);
  }
}

async function closeQuietly(closeFn, label) {
  try {
    await withTimeout(Promise.resolve().then(closeFn), CLOSE_TIMEOUT_MS, label);
  } catch (err) {
    log(`${label} failed:`, errMessage(err));
  }
}

// args 透传，但过滤会破坏 Worker 所有权/隔离的参数：
// --user-data-dir（profile 必须由 Worker 独占管理）、--remote-debugging-*
// （调试端口/管道必须由 playwright-core 独占）。
function filterArgs(args) {
  if (!Array.isArray(args)) return [];
  return args.filter((a) => {
    if (typeof a !== 'string' || a === '') return false;
    if (a === '--user-data-dir' || a.startsWith('--user-data-dir=')) return false;
    if (a.startsWith('--remote-debugging')) return false;
    return true;
  });
}

// channel 与 executablePath 互斥时 executablePath 优先。
function launchOptions(params) {
  const opts = {
    headless: params.headless === undefined ? true : !!params.headless,
    args: filterArgs(params.args),
  };
  const executablePath = typeof params.executablePath === 'string' ? params.executablePath.trim() : '';
  const channel = typeof params.channel === 'string' ? params.channel.trim() : '';
  if (executablePath) {
    opts.executablePath = executablePath;
  } else if (channel === 'chrome' || channel === 'msedge') {
    opts.channel = channel;
  } else if (channel) {
    throw codedError('invalid_params', `unsupported channel: ${channel}`);
  }
  return opts;
}

function proxyOption(proxy) {
  if (!proxy || typeof proxy !== 'object') return undefined;
  const server = typeof proxy.server === 'string' ? proxy.server.trim() : '';
  if (!server) return undefined;
  const out = { server };
  if (typeof proxy.username === 'string' && proxy.username) out.username = proxy.username;
  if (typeof proxy.password === 'string' && proxy.password) out.password = proxy.password;
  if (typeof proxy.bypass === 'string' && proxy.bypass) out.bypass = proxy.bypass;
  return out;
}

function viewportOption(viewport) {
  if (!viewport || typeof viewport !== 'object') return undefined;
  const width = Number(viewport.width);
  const height = Number(viewport.height);
  if (!Number.isFinite(width) || !Number.isFinite(height) || width <= 0 || height <= 0) {
    return undefined;
  }
  return { width: Math.floor(width), height: Math.floor(height) };
}

function contextOptions(params) {
  const opts = { acceptDownloads: true };
  const proxy = proxyOption(params.proxy);
  if (proxy) opts.proxy = proxy;
  const viewport = viewportOption(params.viewport);
  if (viewport) opts.viewport = viewport;
  if (typeof params.userAgent === 'string' && params.userAgent) opts.userAgent = params.userAgent;
  return opts;
}

// ---------------------------------------------------------------------------
// 会话状态
// ---------------------------------------------------------------------------
//
// sessions: pageId -> {
//   pageId, kind: 'isolated'|'persistent', context, page, cdp,
//   browser (persistent 时为 context.browser()，可能为 null),
//   downloadDir, closed: bool（page_closed 事件已发或被主动关闭抑制）,
//   explicitClose: bool（主动关闭中，不发 page_closed，避免同 pageId
//                       重开后旧事件误杀新会话）
// }
//
// sharedBrowser: isolated 会话共享的 browser（同一启动参数时复用）。
// 绝不共享 userDataDir：isolated 走 launch + newContext，profile 由
// playwright-core 用临时目录管理。

const sessions = new Map();
let sharedBrowser = null;
let sharedBrowserKey = null;
let shuttingDown = false;

// 生命周期操作（open/close/probe/shutdown）串行化，避免并发 launch 竞态；
// cdp/page_info/list_pages/ping 不进锁，长导航不阻塞其它请求。
let lifecycleChain = Promise.resolve();
function withLifecycleLock(fn) {
  const run = lifecycleChain.then(fn, fn);
  lifecycleChain = run.then(
    () => undefined,
    () => undefined,
  );
  return run;
}

function emitPageClosed(entry) {
  if (entry.closed) return;
  entry.closed = true;
  // 只有仍是当前注册会话时才发事件；已被同 pageId 新会话替换的旧会话不发。
  if (sessions.get(entry.pageId) === entry) {
    sessions.delete(entry.pageId);
    if (!entry.explicitClose && !shuttingDown) {
      sendEvent('page_closed', { pageId: entry.pageId });
    }
  }
}

function watchSession(entry) {
  entry.page.on('close', () => emitPageClosed(entry));
  entry.context.on('close', () => emitPageClosed(entry));
}

// ---------------------------------------------------------------------------
// CDP 事件转发
// ---------------------------------------------------------------------------
//
// 目标：把该页 CDP 会话的全部事件转发为 {event:'cdp', pageId, method, params}。
// playwright-core 的 CDPSession 只按 method 名逐个 emit，没有公开通配符；
// 其内部 channel 会以 'event' 形式收到 {method, params}。优先挂内部
// channel 拿全量事件；拿不到时退化为订阅一组常用域的已知事件名。

const FALLBACK_CDP_EVENTS = [
  'Page.loadEventFired', 'Page.domContentEventFired', 'Page.frameNavigated',
  'Page.frameAttached', 'Page.frameDetached', 'Page.lifecycleEvent',
  'Page.javascriptDialogOpening', 'Page.javascriptDialogClosed',
  'Page.fileChooserOpened', 'Page.windowOpen',
  'Runtime.consoleAPICalled', 'Runtime.exceptionThrown', 'Runtime.executionContextCreated',
  'Runtime.executionContextDestroyed', 'Runtime.executionContextsCleared',
  'Network.requestWillBeSent', 'Network.responseReceived', 'Network.loadingFinished',
  'Network.loadingFailed', 'Network.dataReceived', 'Network.webSocketCreated',
  'Network.webSocketClosed', 'Network.webSocketFrameReceived', 'Network.webSocketFrameSent',
  'Fetch.requestPaused', 'Fetch.authRequired',
  'Target.targetCreated', 'Target.targetDestroyed', 'Target.targetInfoChanged',
  'Target.attachedToTarget', 'Target.detachedFromTarget',
  'Log.entryAdded', 'Inspector.detached', 'Inspector.targetCrashed',
  'Emulation.virtualTimeBudgetExpired',
  'DOM.documentUpdated', 'Overlay.inspectNodeRequested',
];

function forwardCdpEvents(entry) {
  const forward = (method, params) => {
    if (entry.closed) return;
    sendEvent('cdp', { pageId: entry.pageId, method, params: params === undefined ? {} : params });
  };
  const channel = entry.cdp && entry.cdp._channel;
  if (channel && typeof channel.on === 'function') {
    channel.on('event', (payload) => {
      if (payload && typeof payload.method === 'string') {
        forward(payload.method, payload.params);
      }
    });
    return;
  }
  for (const method of FALLBACK_CDP_EVENTS) {
    try {
      entry.cdp.on(method, (params) => forward(method, params));
    } catch {
      // 单个事件名订阅失败不影响其余
    }
  }
}

// ---------------------------------------------------------------------------
// 下载处理
// ---------------------------------------------------------------------------
//
// page.on('download') -> saveAs 到 downloadDir，并用合成的
// Browser.downloadWillBegin / Browser.downloadProgress 事件上报，
// 与 CDP Browser 域下载事件形状一致，Go 侧可统一处理。

let downloadCounter = 0;

function sanitizeFilename(name) {
  let base = path.basename(String(name || '').replace(/\\/g, '/'));
  base = base.replace(/[\u0000-\u001f\u007f\/\\:*?"<>|]/g, '_');
  base = base.replace(/^\.+/, '').replace(/[. ]+$/, '').trim();
  if (!base) base = 'download';
  if (base.length > 200) {
    const ext = path.extname(base);
    base = base.slice(0, 200 - ext.length) + ext;
  }
  return base;
}

function uniqueDownloadPath(dir, filename) {
  const ext = path.extname(filename);
  const stem = ext ? filename.slice(0, -ext.length) : filename;
  let candidate = path.join(dir, filename);
  for (let i = 1; fs.existsSync(candidate); i++) {
    candidate = path.join(dir, `${stem} (${i})${ext}`);
  }
  // 防路径穿越的最后一道校验：目标必须仍在 downloadDir 内。
  const resolvedDir = path.resolve(dir);
  const resolved = path.resolve(candidate);
  if (resolved !== resolvedDir && !resolved.startsWith(resolvedDir + path.sep)) {
    throw new Error('download path escapes downloadDir');
  }
  return candidate;
}

function watchDownloads(entry) {
  entry.page.on('download', (download) => {
    handleDownload(entry, download).catch((err) => {
      log('download handling failed:', errMessage(err));
    });
  });
}

async function handleDownload(entry, download) {
  downloadCounter += 1;
  const guid = `lever-dl-${Date.now().toString(36)}-${downloadCounter}-${crypto.randomBytes(4).toString('hex')}`;
  let suggestedFilename = 'download';
  let url = '';
  try { suggestedFilename = download.suggestedFilename() || 'download'; } catch { /* keep default */ }
  try { url = download.url() || ''; } catch { /* keep empty */ }

  sendEvent('cdp', {
    pageId: entry.pageId,
    method: 'Browser.downloadWillBegin',
    params: { guid, url, suggestedFilename, frameId: '' },
  });

  const progress = (state, bytes) => {
    sendEvent('cdp', {
      pageId: entry.pageId,
      method: 'Browser.downloadProgress',
      params: { guid, state, receivedBytes: bytes, totalBytes: bytes },
    });
  };

  if (!entry.downloadDir) {
    log(`download ${guid} canceled: no downloadDir for page ${entry.pageId}`);
    try { await download.cancel(); } catch { /* already gone */ }
    progress('canceled', 0);
    return;
  }

  try {
    await fs.promises.mkdir(entry.downloadDir, { recursive: true });
    const target = uniqueDownloadPath(entry.downloadDir, sanitizeFilename(suggestedFilename));
    await download.saveAs(target);
    const failure = await download.failure().catch(() => null);
    if (failure) {
      progress('canceled', 0);
      return;
    }
    let size = 0;
    try { size = (await fs.promises.stat(target)).size; } catch { /* size stays 0 */ }
    progress('completed', size);
  } catch (err) {
    log(`download ${guid} failed:`, errMessage(err));
    try { await download.cancel(); } catch { /* already gone */ }
    progress('canceled', 0);
  }
}

// ---------------------------------------------------------------------------
// isolated 共享 browser
// ---------------------------------------------------------------------------

async function closeSharedBrowser() {
  const browser = sharedBrowser;
  sharedBrowser = null;
  sharedBrowserKey = null;
  if (!browser) return;
  // 有序关闭：先关全部 isolated context，再关 browser。
  // 这里不设 explicitClose：参数变化是新 session_open 的副作用，被结束的
  // 旧会话必须发 page_closed 让 Go 侧同步状态，不能静默消失。
  const isolated = [...sessions.values()].filter((e) => e.kind === 'isolated');
  await Promise.all(isolated.map((entry) => closeQuietly(() => entry.context.close(), `context.close(${entry.pageId})`)));
  for (const entry of isolated) emitPageClosed(entry);
  await closeQuietly(() => browser.close(), 'browser.close(shared)');
}

async function ensureSharedBrowser(params) {
  const opts = launchOptions(params);
  const key = JSON.stringify({
    headless: opts.headless,
    channel: opts.channel || '',
    executablePath: opts.executablePath || '',
    args: opts.args,
  });
  if (sharedBrowser && sharedBrowserKey === key && sharedBrowser.isConnected()) {
    return sharedBrowser;
  }
  if (sharedBrowser) {
    // 启动参数变化（或旧 browser 已断开）：先有序关旧的。
    // 注意这会结束其上全部 isolated 会话，Go 侧应避免混用参数。
    log('shared browser launch params changed or disconnected, closing old browser');
    await closeSharedBrowser();
  }
  const browser = await requirePlaywright().launch(opts);
  sharedBrowser = browser;
  sharedBrowserKey = key;
  browser.on('disconnected', () => {
    if (sharedBrowser === browser) {
      sharedBrowser = null;
      sharedBrowserKey = null;
    }
    // 非主动关闭导致的断开：其上 isolated 会话逐个上报 page_closed。
    for (const entry of [...sessions.values()]) {
      if (entry.kind === 'isolated') emitPageClosed(entry);
    }
  });
  return browser;
}

// ---------------------------------------------------------------------------
// 会话关闭（有序、幂等）
// ---------------------------------------------------------------------------

async function closeSession(entry) {
  entry.explicitClose = true;
  // context.close() 对 persistent 即关整个浏览器；isolated 只关自己的 context，
  // 不动共享 browser。单步超时 5s 兜底，禁止随意 kill。
  await closeQuietly(() => entry.context.close(), `context.close(${entry.pageId})`);
  if (entry.kind === 'persistent' && entry.browser) {
    // persistent 的 context.close 理应已关浏览器；这里再确认一次（幂等）。
    await closeQuietly(() => entry.browser.close(), `browser.close(${entry.pageId})`);
  }
  emitPageClosed(entry);
}

async function closeAllSessions() {
  const entries = [...sessions.values()];
  for (const entry of entries) entry.explicitClose = true;
  // 先全部 context（persistent 即各自浏览器），再共享 browser。
  await Promise.all(entries.map((entry) => closeQuietly(() => entry.context.close(), `context.close(${entry.pageId})`)));
  for (const entry of entries) {
    if (entry.kind === 'persistent' && entry.browser) {
      await closeQuietly(() => entry.browser.close(), `browser.close(${entry.pageId})`);
    }
    emitPageClosed(entry);
  }
  if (sharedBrowser) {
    const browser = sharedBrowser;
    sharedBrowser = null;
    sharedBrowserKey = null;
    await closeQuietly(() => browser.close(), 'browser.close(shared)');
  }
}

// ---------------------------------------------------------------------------
// 方法实现
// ---------------------------------------------------------------------------

function methodPing() {
  return { worker: WORKER_NAME, version: WORKER_VERSION, playwrightCore: playwrightCoreVersion };
}

async function methodSessionOpen(params) {
  const pageId = typeof params.pageId === 'string' ? params.pageId : '';
  if (!pageId) throw codedError('invalid_params', 'pageId is required');
  const kind = params.kind;
  if (kind !== 'isolated' && kind !== 'persistent') {
    throw codedError('invalid_params', `kind must be "isolated" or "persistent", got: ${String(kind)}`);
  }
  if (kind === 'persistent' && !(typeof params.profileDir === 'string' && params.profileDir.trim())) {
    throw codedError('invalid_params', 'profileDir is required for persistent sessions');
  }
  requirePlaywright();

  // 同 pageId 重复 open：先关旧的。
  const existing = sessions.get(pageId);
  if (existing) {
    log(`session_open ${pageId}: closing previous session first`);
    await closeSession(existing);
  }

  let context;
  let page;
  let browser = null;
  let browserVersion = '';
  try {
    if (kind === 'isolated') {
      browser = await ensureSharedBrowser(params);
      context = await browser.newContext(contextOptions(params));
      page = await context.newPage();
      browserVersion = browser.version();
    } else {
      context = await requirePlaywright().launchPersistentContext(params.profileDir, {
        ...launchOptions(params),
        ...contextOptions(params),
      });
      browser = context.browser();
      browserVersion = browser ? browser.version() : '';
      page = context.pages()[0] || (await context.newPage());
      if (browser) {
        browser.on('disconnected', () => {
          const entry = sessions.get(pageId);
          if (entry && entry.context === context) emitPageClosed(entry);
        });
      }
    }
  } catch (err) {
    if (context) await closeQuietly(() => context.close(), `context.close(${pageId}, open rollback)`);
    throw codedError('session_open_failed', truncate(errMessage(err), 2000));
  }

  const entry = {
    pageId,
    kind,
    context,
    page,
    cdp: null,
    browser: kind === 'persistent' ? browser : null,
    downloadDir: typeof params.downloadDir === 'string' && params.downloadDir ? params.downloadDir : null,
    closed: false,
    explicitClose: false,
  };

  try {
    entry.cdp = await context.newCDPSession(page);
  } catch (err) {
    await closeQuietly(() => context.close(), `context.close(${pageId}, cdp rollback)`);
    throw codedError('session_open_failed', `failed to create CDP session: ${truncate(errMessage(err), 2000)}`);
  }

  sessions.set(pageId, entry);
  forwardCdpEvents(entry);
  watchDownloads(entry);
  watchSession(entry);

  // 初始导航：失败不抛（页面已存在，错误页仍可截图），错误放 navError。
  let navError;
  const url = typeof params.url === 'string' ? params.url : '';
  if (url && url !== 'about:blank') {
    try {
      await page.goto(url, { waitUntil: 'domcontentloaded', timeout: NAV_TIMEOUT_MS });
    } catch (err) {
      navError = truncate(errMessage(err), 2000);
      log(`session_open ${pageId} initial navigation failed:`, navError);
    }
  }

  let title = '';
  try { title = await page.title(); } catch { /* page may be on an error page */ }
  let currentUrl = url || 'about:blank';
  try { currentUrl = page.url(); } catch { /* keep requested url */ }

  const result = { pageId, url: currentUrl, title, browserVersion };
  if (navError) result.navError = navError;
  return result;
}

async function methodSessionClose(params) {
  const pageId = typeof params.pageId === 'string' ? params.pageId : '';
  if (!pageId) throw codedError('invalid_params', 'pageId is required');
  const entry = sessions.get(pageId);
  if (entry) await closeSession(entry);
  return { closed: true };
}

function getSession(pageId) {
  const entry = typeof pageId === 'string' ? sessions.get(pageId) : undefined;
  if (!entry) throw codedError('page_not_found', `page not found: ${String(pageId)}`);
  return entry;
}

async function methodCdp(params) {
  const entry = getSession(params.pageId);
  const method = typeof params.method === 'string' ? params.method : '';
  if (!method) throw codedError('invalid_params', 'method is required');
  try {
    const result = await entry.cdp.send(method, params.params === undefined ? {} : params.params);
    return result === undefined ? {} : result;
  } catch (err) {
    throw codedError('cdp_error', truncate(errMessage(err), 2000));
  }
}

async function methodPageInfo(params) {
  const entry = getSession(params.pageId);
  let url = '';
  let title = '';
  try { url = entry.page.url(); } catch { /* closed mid-flight */ }
  try { title = await entry.page.title(); } catch { /* closed mid-flight */ }
  return { url, title };
}

async function methodListPages() {
  const pages = [];
  for (const entry of sessions.values()) {
    let url = '';
    let title = '';
    try { url = entry.page.url(); } catch { /* closed mid-flight */ }
    try { title = await entry.page.title(); } catch { /* closed mid-flight */ }
    pages.push({ pageId: entry.pageId, url, title, kind: entry.kind });
  }
  return { pages };
}

async function methodProbe(params) {
  requirePlaywright();
  const opts = launchOptions({ ...params, headless: true });
  let browser = null;
  let context = null;
  try {
    browser = await requirePlaywright().launch(opts);
    context = await browser.newContext({ acceptDownloads: true });
    const page = await context.newPage();
    await page.goto('about:blank');
    let executablePath = '';
    if (opts.executablePath) {
      executablePath = opts.executablePath;
    } else if (!opts.channel) {
      try { executablePath = requirePlaywright().executablePath() || ''; } catch { executablePath = ''; }
    }
    // channel 模式下 playwright-core 不暴露解析后的真实路径，返回 ""。
    return { ok: true, browserVersion: browser.version(), executablePath };
  } catch (err) {
    throw codedError('probe_failed', truncate(errMessage(err), 500));
  } finally {
    if (context) await closeQuietly(() => context.close(), 'context.close(probe)');
    if (browser) await closeQuietly(() => browser.close(), 'browser.close(probe)');
  }
}

async function methodShutdown() {
  shuttingDown = true;
  await closeAllSessions();
  return { shutdown: true };
}

const LIFECYCLE_METHODS = new Set(['session_open', 'session_close', 'probe', 'shutdown']);

async function dispatch(method, params) {
  switch (method) {
    case 'ping': return methodPing();
    case 'session_open': return methodSessionOpen(params);
    case 'session_close': return methodSessionClose(params);
    case 'cdp': return methodCdp(params);
    case 'page_info': return methodPageInfo(params);
    case 'list_pages': return methodListPages();
    case 'probe': return methodProbe(params);
    case 'shutdown': return methodShutdown();
    default: throw codedError('unknown_method', `unknown method: ${String(method)}`);
  }
}

// ---------------------------------------------------------------------------
// 主循环与退出
// ---------------------------------------------------------------------------

let exitStarted = false;
async function gracefulExit(code) {
  if (exitStarted) return;
  exitStarted = true;
  shuttingDown = true;
  try {
    await closeAllSessions();
  } catch (err) {
    log('graceful close failed:', errMessage(err));
  }
  process.exit(code);
}

process.on('SIGTERM', () => { log('SIGTERM received'); gracefulExit(0); });
process.on('SIGINT', () => { log('SIGINT received'); gracefulExit(0); });

process.on('uncaughtException', (err) => {
  // 结构化容错：记录后继续服务，不崩进程。
  log('uncaughtException:', err && err.stack ? err.stack : errMessage(err));
});
process.on('unhandledRejection', (err) => {
  log('unhandledRejection:', err && err.stack ? err.stack : errMessage(err));
});
process.stdout.on('error', (err) => {
  stdoutBroken = true;
  log('stdout error:', errMessage(err));
  gracefulExit(0);
});

const rl = createInterface({ input: process.stdin, crlfDelay: Infinity });

rl.on('line', (line) => {
  const trimmed = line.trim();
  if (!trimmed) return;
  let req;
  try {
    req = JSON.parse(trimmed);
  } catch (err) {
    log('invalid JSON line on stdin:', truncate(trimmed, 200));
    return;
  }
  const id = req && typeof req.id === 'number' ? req.id : null;
  const method = req && typeof req.method === 'string' ? req.method : '';
  const params = req && req.params && typeof req.params === 'object' ? req.params : {};

  const run = async () => {
    try {
      const result = await dispatch(method, params);
      sendResult(id, result);
      if (method === 'shutdown') {
        // 响应已写出后再退出；给 stdout 一拍刷盘时间。
        setTimeout(() => process.exit(0), 10);
      }
    } catch (err) {
      const code = err && typeof err.code === 'string' ? err.code : 'internal_error';
      if (code === 'internal_error') log(`method ${method} failed:`, err && err.stack ? err.stack : errMessage(err));
      sendError(id, code, errMessage(err));
    }
  };

  if (LIFECYCLE_METHODS.has(method)) {
    withLifecycleLock(run).catch((err) => log('lifecycle dispatch failed:', errMessage(err)));
  } else {
    run().catch((err) => log('dispatch failed:', errMessage(err)));
  }
});

rl.on('close', () => {
  // stdin EOF = Go 侧已退出/断开，有序关闭后退出，不留孤儿浏览器。
  if (!exitStarted) {
    log('stdin closed, shutting down');
    gracefulExit(0);
  }
});

log(`ready (playwright-core ${playwrightCoreVersion})`);
