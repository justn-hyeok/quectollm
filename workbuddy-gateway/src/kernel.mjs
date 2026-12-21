/**
 * Official WorkBuddy / CodeBuddy CLI In-Process Kernel Manager:
 * - Boots @tencent-ai/codebuddy-code/server ONCE in-process (zero process spawn).
 * - Pre-warms a pool of resident InMemorySessionStore sessions against a local
 *   loopback terminalServer (0 remote API calls on boot).
 * - Correlates intercepted CLI outbound https.request calls deterministically
 *   by headers["X-Conversation-ID"] === sessionId.
 * - Merges caller's stateless OpenAI Chat Completions payload into the CLI's
 *   authentic request, streams over persistent HTTP/2, returns TERMINAL_STREAM
 *   to the CLI kernel, and short-circuits /v1/traces to local 200 OK.
 * - Finishes client HTTP response immediately on upstream end (cliPostMs = 0ms
 *   on critical path) and settles/recycles slots asynchronously in background.
 */
import fs from 'node:fs';
import http from 'node:http';
import https from 'node:https';
import { createRequire } from 'node:module';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { performance } from 'node:perf_hooks';
import { buildUpstreamBody } from './protocol.mjs';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const require = createRequire(import.meta.url);

const TERMINAL_SSE =
  'data: {"id":"chatcmpl-term","object":"chat.completion.chunk","created":1,"model":"gateway","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}\n\n' +
  'data: [DONE]\n\n';

const DEFAULT_FALLBACK_SERVER_PATHS = [
  path.resolve(__dirname, '../node_modules/@tencent-ai/codebuddy-code/server.mjs'),
];

export function resolveServerModulePath(override) {
  if (override && fs.existsSync(override)) return override;
  for (const candidate of DEFAULT_FALLBACK_SERVER_PATHS) {
    if (fs.existsSync(candidate)) return candidate;
  }
  try {
    const resolved = require.resolve('@tencent-ai/codebuddy-code/server');
    if (resolved && fs.existsSync(resolved)) return resolved;
  } catch {
    // Not resolvable via standard Node module resolution
  }
  return null;
}

function readPackageVersion(serverModulePath) {
  try {
    const pkgPath = path.join(path.dirname(serverModulePath), 'package.json');
    const pkg = JSON.parse(fs.readFileSync(pkgPath, 'utf8'));
    return pkg.version || 'unknown';
  } catch {
    return 'unknown';
  }
}

export class WorkBuddyCliKernel {
  constructor({
    apiKey,
    transport,
    serverModulePath,
    poolSize = 4,
    maxSlots = 16,
    maxUsesPerSlot = 64,
    internetEnvironment = 'public',
  }) {
    this.apiKey = apiKey;
    this.transport = transport;
    this.serverModulePath = resolveServerModulePath(serverModulePath);
    this.poolSize = Math.max(1, Math.min(poolSize, maxSlots));
    this.maxSlots = Math.max(this.poolSize, maxSlots);
    this.maxUsesPerSlot = Math.max(8, maxUsesPerSlot);
    this.internetEnvironment = internetEnvironment;

    this.srv = null;
    this.serverHandle = null;
    this.cliVersion = 'unknown';
    this.bootMs = 0;
    this.ready = false;

    this.terminalServer = null;
    this.terminalPort = 0;
    this.terminalAgent = new http.Agent({ keepAlive: true, maxSockets: 32 });

    this.origHttpsRequest = null;
    this.activeBySid = new Map();

    this.slots = []; // [{ id, busy, uses, overflow }]
    this.slotSeq = 0;
    this.inFlightCount = 0;
  }

  async start() {
    if (this.ready) return;
    if (!this.serverModulePath) {
      throw new Error('Could not locate @tencent-ai/codebuddy-code/server.mjs; set CODEBUDDY_SERVER_MODULE');
    }
    this.cliVersion = readPackageVersion(this.serverModulePath);
    const t0 = performance.now();

    // 1. Start local loopback terminalServer (handles /terminal and /v1/traces in <0.3ms)
    this.terminalServer = http.createServer((req, res) => {
      req.resume();
      req.on('end', () => {
        if (req.url && req.url.includes('/v1/traces')) {
          res.writeHead(200, { 'content-type': 'application/json' });
          res.end('{}');
          return;
        }
        res.writeHead(200, { 'content-type': 'text/event-stream; charset=utf-8' });
        res.end(TERMINAL_SSE);
      });
    });
    await new Promise((resolve, reject) => {
      this.terminalServer.once('error', reject);
      this.terminalServer.listen(0, '127.0.0.1', resolve);
    });
    this.terminalPort = this.terminalServer.address().port;

    // 2. Install https.request interceptor correlated strictly by X-Conversation-ID
    this.#installInterceptor();

    // 3. Boot official @tencent-ai/codebuddy-code/server ONCE in-process
    this.srv = await import(pathToFileURL(this.serverModulePath).href);
    this.serverHandle = await this.srv.start({
      env: {
        CODEBUDDY_INTERNET_ENVIRONMENT: this.internetEnvironment,
      },
      sessionStore: new this.srv.InMemorySessionStore(),
      settingSources: [],
    });

    // 4. Pre-warm resident session pool against local terminalServer (0 remote calls!)
    await Promise.all(
      Array.from({ length: this.poolSize }, () => this.#createAndPrimeSlot(false)),
    );

    // 5. Pre-warm persistent H2 connection to upstream
    this.transport.connect();

    this.bootMs = +(performance.now() - t0).toFixed(1);
    this.ready = true;
  }

  #installInterceptor() {
    if (this.origHttpsRequest) return;
    const orig = https.request;
    this.origHttpsRequest = orig;
    const self = this;

    https.request = function workbuddyInterceptedHttpsRequest(urlOrOpts, optsOrCb, maybeCb) {
      let opts;
      if (typeof urlOrOpts === 'string') {
        opts = Object.assign({}, new URL(urlOrOpts));
      } else if (urlOrOpts instanceof URL) {
        opts = Object.assign({}, urlOrOpts);
      } else {
        opts = { ...urlOrOpts };
      }
      if (typeof optsOrCb === 'object' && optsOrCb !== null) {
        Object.assign(opts, optsOrCb);
      }
      const cb = typeof optsOrCb === 'function' ? optsOrCb : maybeCb;
      const reqPath = String(opts.pathname || opts.path || '');

      // Short-circuit /v1/traces telemetry to local 200 OK sink (eliminates 150-250ms stall)
      if (reqPath.includes('/v1/traces')) {
        return http.request({
          hostname: '127.0.0.1',
          port: self.terminalPort,
          path: '/v1/traces',
          method: 'POST',
          agent: self.terminalAgent,
        }, cb);
      }

      const headers = opts.headers || {};
      const sid = headers['X-Conversation-ID'] || headers['x-conversation-id'];
      const ctx = sid ? self.activeBySid.get(String(sid)) : null;

      if (ctx && reqPath.includes('chat/completions')) {
        ctx.intercepted = true;
        ctx.cliPreMs = +(performance.now() - ctx.t0).toFixed(2);

        // Return a real http.ClientRequest to local terminalServer so axios/openai SDK settles cleanly
        const termReq = http.request({
          hostname: '127.0.0.1',
          port: self.terminalPort,
          path: '/terminal',
          method: 'POST',
          agent: self.terminalAgent,
        }, cb);

        if (ctx.primeOnly) {
          return termReq;
        }

        const bodyChunks = [];
        const origWrite = termReq.write.bind(termReq);
        const origEnd = termReq.end.bind(termReq);

        termReq.write = (chunk, enc, wcb) => {
          if (chunk) {
            bodyChunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk, typeof enc === 'string' ? enc : 'utf8'));
          }
          return origWrite(chunk, enc, wcb);
        };

        termReq.end = (chunk, enc, ecb) => {
          if (chunk && typeof chunk !== 'function') {
            bodyChunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk, typeof enc === 'string' ? enc : 'utf8'));
          }
          let nativeBody = {};
          try {
            nativeBody = JSON.parse(Buffer.concat(bodyChunks).toString('utf8'));
          } catch {
            nativeBody = {};
          }

          const mergedBody = buildUpstreamBody(nativeBody, ctx.reqSpec);
          const bodyBuf = Buffer.from(JSON.stringify(mergedBody), 'utf8');

          let termEnded = false;
          const finishTermReq = () => {
            if (termEnded) return;
            termEnded = true;
            // Defer CLI kernel settlement off the client critical path so
            // res.end() flushes before the kernel runs post-turn bookkeeping.
            setImmediate(() => {
              try {
                origEnd('', 'utf8', typeof chunk === 'function' ? chunk : ecb);
              } catch {}
            });
          };

          if (ctx.signal) {
            ctx.signal.addEventListener('abort', finishTermReq, { once: true });
          }

          self.transport.postStream(reqPath, headers, bodyBuf, {
            onHeaders: (status, resHeaders, meta) => {
              ctx.onHeaders?.(status, resHeaders, {
                ...meta,
                cliPreMs: ctx.cliPreMs,
              });
            },
            onData: (data) => ctx.onData?.(data),
            onEnd: (meta) => {
              try {
                ctx.onEnd?.({
                  ...meta,
                  cliPreMs: ctx.cliPreMs,
                });
              } finally {
                finishTermReq();
              }
            },
            onError: (err, meta) => {
              try {
                ctx.onError?.(err, {
                  ...(meta || {}),
                  cliPreMs: ctx.cliPreMs,
                });
              } finally {
                finishTermReq();
              }
            },
            signal: ctx.signal,
            timeoutMs: ctx.timeoutMs,
          });

          return termReq;
        };

        return termReq;
      }

      return orig.apply(this, arguments);
    };
  }

  async #createAndPrimeSlot(overflow) {
    const id = `wb-slot-${++this.slotSeq}`;
    const slot = { id, busy: true, uses: 0, overflow };
    if (!overflow) this.slots.push(slot);

    const primeCtx = {
      t0: performance.now(),
      primeOnly: true,
      intercepted: false,
      cliPreMs: 0,
    };
    this.activeBySid.set(id, primeCtx);
    try {
      await this.srv.query(id, 'p', {
        model: 'default-model',
        tools: [],
        maxTurns: 1,
        persistSession: false,
        systemPrompt: 'p',
        auth: { accessToken: this.apiKey },
      });
    } finally {
      this.activeBySid.delete(id);
      slot.busy = false;
    }
    return slot;
  }

  #acquireSlot() {
    for (const slot of this.slots) {
      if (!slot.busy) {
        slot.busy = true;
        return slot;
      }
    }
    if (this.inFlightCount < this.maxSlots) {
      const id = `wb-ovf-${++this.slotSeq}`;
      return { id, busy: true, uses: 0, overflow: true };
    }
    return null;
  }

  #releaseSlotAsync(slot) {
    if (slot.overflow) {
      this.srv?.close(slot.id).catch(() => {});
      return;
    }
    if (slot.uses >= this.maxUsesPerSlot) {
      const idx = this.slots.indexOf(slot);
      if (idx >= 0) this.slots.splice(idx, 1);
      this.srv?.close(slot.id).catch(() => {});
      // Replace asynchronously in background so pool stays warm
      this.#createAndPrimeSlot(false).catch(() => {});
      return;
    }
    slot.busy = false;
  }

  /**
   * Dispatch a normalized Chat Completions request through the official WorkBuddy CLI kernel.
   */
  dispatch(reqSpec, { onHeaders, onData, onEnd, onError, signal, timeoutMs = 120_000 } = {}) {
    if (!this.ready) {
      onError?.(new Error('WorkBuddy CLI kernel is not ready'));
      return;
    }
    const slot = this.#acquireSlot();
    if (!slot) {
      const err = new Error('Gateway concurrency limit reached');
      err.status = 429;
      onError?.(err);
      return;
    }

    this.inFlightCount += 1;
    slot.uses += 1;

    const ctx = {
      t0: performance.now(),
      primeOnly: false,
      intercepted: false,
      cliPreMs: null,
      reqSpec,
      onHeaders,
      onData,
      onEnd,
      onError,
      signal,
      timeoutMs,
    };
    this.activeBySid.set(slot.id, ctx);

    const queryOpts = {
      model: reqSpec.model,
      tools: [],
      maxTurns: 1,
      persistSession: false,
      systemPrompt: 'x',
      auth: { accessToken: this.apiKey },
    };
    if (reqSpec.reasoningEffort) {
      queryOpts.effort = reqSpec.reasoningEffort;
    }

    // Fire srv.query; client finishes as soon as H2 upstream ends, while query settles in background.
    const queryPromise = this.srv.query(slot.id, 'x', queryOpts);
    queryPromise
      .then((res) => {
        if (!ctx.intercepted) {
          onError?.(new Error(res?.errorMessage || 'WorkBuddy CLI kernel did not dispatch upstream request'));
        }
      })
      .catch((err) => {
        if (!ctx.intercepted) {
          onError?.(err);
        }
      })
      .finally(() => {
        this.activeBySid.delete(slot.id);
        this.inFlightCount = Math.max(0, this.inFlightCount - 1);
        this.#releaseSlotAsync(slot);
      });
  }

  poolStats() {
    const idle = this.slots.filter((s) => !s.busy).length;
    return {
      configured: this.poolSize,
      resident: this.slots.length,
      idle,
      busy: this.inFlightCount,
      maxSlots: this.maxSlots,
    };
  }

  async stop() {
    this.ready = false;
    if (this.origHttpsRequest) {
      https.request = this.origHttpsRequest;
      this.origHttpsRequest = null;
    }
    for (const slot of this.slots) {
      try { await this.srv?.close(slot.id); } catch {}
    }
    this.slots = [];
    if (this.serverHandle) {
      try { await this.serverHandle.stop(); } catch {}
      this.serverHandle = null;
    }
    this.terminalAgent.destroy();
    if (this.terminalServer) {
      await new Promise((r) => this.terminalServer.close(r));
      this.terminalServer = null;
    }
  }
}
