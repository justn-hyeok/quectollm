/**
 * OpenAI-compatible HTTP server for WorkBuddy CLI Gateway.
 * - Constant-time Bearer token auth on /v1/* and /admin/*
 * - Loopback-safe GET /health with rolling p50/p95/p99 latency stats
 * - GET /v1/models, GET /v1/models/:id
 * - POST /v1/chat/completions (streaming SSE + non-streaming JSON + L1 cache + singleflight)
 * - POST /admin/refresh-models
 */
import { timingSafeEqual } from 'node:crypto';
import http from 'node:http';
import { performance } from 'node:perf_hooks';
import {
  GatewayHttpError,
  createCompletionAggregator,
  createSseNormalizer,
  normalizeChatRequest,
  redactSecrets,
} from './protocol.mjs';
import {
  L1ResponseCache,
  Singleflight,
  computeCacheKey,
  isCacheEligible,
} from './cache.mjs';

const MAX_BODY_BYTES = 16 * 1024 * 1024;

class RollingStats {
  constructor(capacity = 256) {
    this.capacity = capacity;
    this.samples = [];
  }

  record(ms) {
    if (typeof ms !== 'number' || !Number.isFinite(ms) || ms < 0) return;
    this.samples.push(ms);
    if (this.samples.length > this.capacity) {
      this.samples.shift();
    }
  }

  summary() {
    if (this.samples.length === 0) return { count: 0, p50: null, p95: null, p99: null };
    const sorted = [...this.samples].sort((a, b) => a - b);
    const pick = (q) => +sorted[Math.min(sorted.length - 1, Math.floor(q * (sorted.length - 1)))].toFixed(2);
    return {
      count: sorted.length,
      p50: pick(0.5),
      p95: pick(0.95),
      p99: pick(0.99),
    };
  }
}

function constantTimeTokenMatch(provided, expected) {
  if (typeof provided !== 'string' || typeof expected !== 'string' || !expected) return false;
  const a = Buffer.from(provided, 'utf8');
  const b = Buffer.from(expected, 'utf8');
  if (a.length !== b.length) return false;
  return timingSafeEqual(a, b);
}

function sendJson(res, status, payload, extraHeaders = {}) {
  const body = JSON.stringify(payload);
  res.writeHead(status, {
    'content-type': 'application/json; charset=utf-8',
    'content-length': Buffer.byteLength(body, 'utf8'),
    'cache-control': 'no-store',
    ...extraHeaders,
  });
  res.end(body);
}

function sendOpenAiError(res, status, message, type = 'invalid_request_error', code = 'gateway_error', extraHeaders = {}) {
  sendJson(res, status, {
    error: {
      message,
      type,
      code,
    },
  }, extraHeaders);
}

function readJsonBody(req, maxBytes = MAX_BODY_BYTES) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let total = 0;
    req.on('data', (chunk) => {
      total += chunk.length;
      if (total > maxBytes) {
        req.destroy();
        reject(new GatewayHttpError(413, 'payload_too_large', `Request body exceeds ${maxBytes} bytes`));
        return;
      }
      chunks.push(chunk);
    });
    req.on('end', () => {
      try {
        const text = Buffer.concat(chunks).toString('utf8');
        resolve(text ? JSON.parse(text) : {});
      } catch {
        reject(new GatewayHttpError(400, 'invalid_json', 'Malformed JSON request body'));
      }
    });
    req.on('error', (err) => reject(err));
  });
}

function replayCompletionAsSse(res, completion, extraHeaders = {}) {
  res.writeHead(200, {
    'content-type': 'text/event-stream; charset=utf-8',
    'cache-control': 'no-cache, no-transform',
    connection: 'keep-alive',
    ...extraHeaders,
  });
  const choice = completion.choices?.[0];
  const msg = choice?.message || {};
  const base = {
    id: completion.id || 'chatcmpl-cache',
    object: 'chat.completion.chunk',
    created: completion.created || Math.floor(Date.now() / 1000),
    model: completion.model,
  };

  if (typeof msg.reasoning_content === 'string' && msg.reasoning_content.length > 0) {
    res.write(`data: ${JSON.stringify({
      ...base,
      choices: [{ index: 0, delta: { role: 'assistant', reasoning_content: msg.reasoning_content }, finish_reason: null }],
    })}\n\n`);
  }
  if (typeof msg.content === 'string' && msg.content.length > 0) {
    res.write(`data: ${JSON.stringify({
      ...base,
      choices: [{ index: 0, delta: { role: 'assistant', content: msg.content }, finish_reason: null }],
    })}\n\n`);
  }
  if (Array.isArray(msg.tool_calls) && msg.tool_calls.length > 0) {
    res.write(`data: ${JSON.stringify({
      ...base,
      choices: [{
        index: 0,
        delta: {
          role: 'assistant',
          tool_calls: msg.tool_calls.map((tc, index) => ({
            index,
            id: tc.id,
            type: tc.type || 'function',
            function: tc.function,
          })),
        },
        finish_reason: null,
      }],
    })}\n\n`);
  }
  res.write(`data: ${JSON.stringify({
    ...base,
    choices: [{ index: 0, delta: {}, finish_reason: choice?.finish_reason || 'stop' }],
    ...(completion.usage ? { usage: completion.usage } : {}),
  })}\n\n`);
  res.end('data: [DONE]\n\n');
}

export function createGatewayServer({
  token,
  catalog,
  kernel,
  transport,
  apiKey = '',
  cache = new L1ResponseCache(),
  singleflight = new Singleflight(),
  log = () => {},
}) {
  const stats = {
    cliPreMs: new RollingStats(),
    gatewayOverheadMs: new RollingStats(),
    upstreamMs: new RollingStats(),
    cacheHitMs: new RollingStats(),
    totalRequests: 0,
    errors: 0,
  };

  function checkAuth(req) {
    const auth = req.headers.authorization || '';
    if (!auth.startsWith('Bearer ')) return false;
    return constantTimeTokenMatch(auth.slice(7).trim(), token);
  }

  function runUpstreamNonStreaming(reqSpec, signal) {
    return new Promise((resolve, reject) => {
      const normalizer = createSseNormalizer(reqSpec.model);
      const aggregator = createCompletionAggregator(reqSpec.model);
      let status = 0;
      let errChunks = [];
      let cliPreMs = 0;
      let transportUsed = 'h2';

      kernel.dispatch(reqSpec, {
        signal,
        onHeaders: (st, _hdrs, meta) => {
          status = st;
          cliPreMs = meta?.cliPreMs ?? 0;
          transportUsed = meta?.transport || 'h2';
        },
        onData: (chunk) => {
          if (status !== 200) {
            errChunks.push(chunk);
            return;
          }
          const events = normalizer.push(chunk.toString('utf8'));
          for (const ev of events) {
            if (!ev.done && ev.chunk) aggregator.apply(ev.chunk);
          }
        },
        onEnd: (meta) => {
          const upstreamMs = meta?.upstreamMs ?? 0;
          if (status !== 200) {
            const rawErr = Buffer.concat(errChunks).toString('utf8');
            resolve({
              ok: false,
              status: status || 502,
              rawErr,
              cliPreMs,
              upstreamMs,
              transport: meta?.transport || transportUsed,
            });
            return;
          }
          const tail = normalizer.end();
          for (const ev of tail.events) {
            if (!ev.done && ev.chunk) aggregator.apply(ev.chunk);
          }
          resolve({
            ok: true,
            status: 200,
            completion: aggregator.build(),
            cliPreMs,
            upstreamMs,
            transport: meta?.transport || transportUsed,
          });
        },
        onError: (err, meta) => {
          reject(Object.assign(err, {
            cliPreMs: meta?.cliPreMs ?? cliPreMs,
            upstreamMs: meta?.upstreamMs ?? 0,
            transport: meta?.transport || transportUsed,
          }));
        },
      });
    });
  }

  function handleUpstreamErrorBody(model, status, rawErr) {
    let parsed = null;
    try { parsed = JSON.parse(rawErr); } catch {}
    const code = Number(parsed?.code);
    if (code === 11158 || code === 11102) {
      catalog.markDenied(model, code, parsed?.msg || `WorkBuddy error ${code}`);
    }
    const msg = parsed?.msg || parsed?.error?.message || rawErr.slice(0, 300) || `Upstream HTTP ${status}`;
    return {
      status: status >= 400 && status < 600 ? status : 502,
      code: Number.isFinite(code) ? `workbuddy_${code}` : 'upstream_error',
      message: redactSecrets(msg, [apiKey, token]),
    };
  }

  async function handleChatCompletions(req, res) {
    const tReq0 = performance.now();
    stats.totalRequests += 1;

    let body;
    let reqSpec;
    try {
      body = await readJsonBody(req);
      reqSpec = normalizeChatRequest(body, catalog);
    } catch (err) {
      stats.errors += 1;
      const status = err instanceof GatewayHttpError ? err.status : 400;
      sendOpenAiError(res, status, redactSecrets(err.message, [apiKey, token]), err.type || 'invalid_request_error', err.code || 'invalid_request');
      return;
    }

    const cacheAllowed = isCacheEligible(reqSpec, req.headers);
    const cacheKey = cacheAllowed ? computeCacheKey(reqSpec) : null;

    // 1. Sub-millisecond L1 Cache Hit
    if (cacheKey) {
      const cached = cache.get(cacheKey);
      if (cached) {
        const hitMs = +(performance.now() - tReq0).toFixed(2);
        stats.cacheHitMs.record(hitMs);
        const hdrs = {
          'x-workbuddy-cache': 'HIT',
          'x-workbuddy-cli-pre-ms': '0',
          'x-workbuddy-gateway-overhead-ms': String(hitMs),
          'x-workbuddy-upstream-ms': '0',
          'x-workbuddy-transport': 'l1-ram',
        };
        if (reqSpec.stream) {
          replayCompletionAsSse(res, cached, hdrs);
        } else {
          sendJson(res, 200, cached, hdrs);
        }
        return;
      }
    }

    const ac = new AbortController();
    req.on('close', () => {
      if (!res.writableEnded) ac.abort();
    });

    // 2. Non-streaming path (supports Singleflight coalescing + L1 cache write)
    if (!reqSpec.stream) {
      const exec = () => runUpstreamNonStreaming(reqSpec, ac.signal);
      let result;
      let cacheHeader = cacheAllowed ? 'MISS' : 'BYPASS';
      try {
        if (cacheKey) {
          const sf = singleflight.run(cacheKey, exec);
          if (!sf.leader) cacheHeader = 'COALESCED';
          result = await sf.promise;
        } else {
          result = await exec();
        }
      } catch (err) {
        if (ac.signal.aborted || res.writableEnded) return;
        stats.errors += 1;
        const st = err.status || 502;
        sendOpenAiError(res, st, redactSecrets(err.message, [apiKey, token]), 'upstream_error', 'upstream_failure');
        return;
      }

      if (res.writableEnded) return;
      const totalMs = +(performance.now() - tReq0).toFixed(2);
      const overheadMs = +Math.max(0, totalMs - (result.upstreamMs || 0)).toFixed(2);
      stats.cliPreMs.record(result.cliPreMs || 0);
      stats.gatewayOverheadMs.record(overheadMs);
      stats.upstreamMs.record(result.upstreamMs || 0);

      const telemetryHeaders = {
        'x-workbuddy-cache': cacheHeader,
        'x-workbuddy-cli-pre-ms': String(result.cliPreMs ?? 0),
        'x-workbuddy-gateway-overhead-ms': String(overheadMs),
        'x-workbuddy-upstream-ms': String(result.upstreamMs ?? 0),
        'x-workbuddy-transport': result.transport || 'h2',
      };

      if (!result.ok) {
        stats.errors += 1;
        const mapped = handleUpstreamErrorBody(reqSpec.model, result.status, result.rawErr);
        sendOpenAiError(res, mapped.status, mapped.message, 'upstream_error', mapped.code, telemetryHeaders);
        return;
      }

      if (cacheKey) {
        cache.put(cacheKey, result.completion);
      }
      sendJson(res, 200, result.completion, telemetryHeaders);
      return;
    }

    // 3. Zero-copy streaming SSE path
    const normalizer = createSseNormalizer(reqSpec.model);
    const aggregator = cacheKey ? createCompletionAggregator(reqSpec.model) : null;
    let upstreamStatus = 0;
    let errChunks = [];
    let headersSent = false;
    let cliPreMs = 0;
    let transportUsed = 'h2';

    kernel.dispatch(reqSpec, {
      signal: ac.signal,
      onHeaders: (status, _hdrs, meta) => {
        if (res.writableEnded) return;
        upstreamStatus = status;
        cliPreMs = meta?.cliPreMs ?? 0;
        transportUsed = meta?.transport || 'h2';
        if (status === 200) {
          const preTotalMs = +(performance.now() - tReq0).toFixed(2);
          const preOverheadMs = +Math.max(0, preTotalMs - (meta?.headersMs || 0)).toFixed(2);
          headersSent = true;
          res.writeHead(200, {
            'content-type': 'text/event-stream; charset=utf-8',
            'cache-control': 'no-cache, no-transform',
            connection: 'keep-alive',
            'x-workbuddy-cache': cacheAllowed ? 'MISS' : 'BYPASS',
            'x-workbuddy-cli-pre-ms': String(cliPreMs),
            'x-workbuddy-gateway-overhead-ms': String(preOverheadMs),
            'x-workbuddy-transport': transportUsed,
          });
          res.flushHeaders?.();
        }
      },
      onData: (chunk) => {
        if (res.writableEnded) return;
        if (upstreamStatus !== 200) {
          errChunks.push(chunk);
          return;
        }
        const events = normalizer.push(chunk.toString('utf8'));
        for (const ev of events) {
          if (ev.done) {
            res.write('data: [DONE]\n\n');
          } else if (ev.chunk) {
            if (aggregator) aggregator.apply(ev.chunk);
            res.write(`data: ${JSON.stringify(ev.chunk)}\n\n`);
          }
        }
      },
      onEnd: (meta) => {
        if (res.writableEnded) return;
        const upstreamMs = meta?.upstreamMs ?? 0;
        const totalMs = +(performance.now() - tReq0).toFixed(2);
        const overheadMs = +Math.max(0, totalMs - upstreamMs).toFixed(2);
        stats.cliPreMs.record(cliPreMs);
        stats.gatewayOverheadMs.record(overheadMs);
        stats.upstreamMs.record(upstreamMs);

        if (upstreamStatus !== 200) {
          stats.errors += 1;
          const mapped = handleUpstreamErrorBody(reqSpec.model, upstreamStatus, Buffer.concat(errChunks).toString('utf8'));
          sendOpenAiError(res, mapped.status, mapped.message, 'upstream_error', mapped.code, {
            'x-workbuddy-cache': cacheAllowed ? 'MISS' : 'BYPASS',
            'x-workbuddy-cli-pre-ms': String(cliPreMs),
            'x-workbuddy-gateway-overhead-ms': String(overheadMs),
            'x-workbuddy-upstream-ms': String(upstreamMs),
            'x-workbuddy-transport': meta?.transport || transportUsed,
          });
          return;
        }

        const tail = normalizer.end();
        for (const ev of tail.events) {
          if (ev.done) {
            res.write('data: [DONE]\n\n');
          } else if (ev.chunk) {
            if (aggregator) aggregator.apply(ev.chunk);
            res.write(`data: ${JSON.stringify(ev.chunk)}\n\n`);
          }
        }
        if (!tail.sawDone) {
          res.write('data: [DONE]\n\n');
        }
        res.end();
        if (cacheKey && aggregator) {
          cache.put(cacheKey, aggregator.build());
        }
      },
      onError: (err) => {
        if (ac.signal.aborted || res.writableEnded) return;
        stats.errors += 1;
        if (!headersSent) {
          sendOpenAiError(res, err.status || 502, redactSecrets(err.message, [apiKey, token]), 'upstream_error', 'upstream_failure');
        } else {
          res.write(`data: ${JSON.stringify({ error: { message: redactSecrets(err.message, [apiKey, token]), type: 'upstream_error' } })}\n\n`);
          res.end('data: [DONE]\n\n');
        }
      },
    });
  }

  const server = http.createServer((req, res) => {
    req.socket?.setNoDelay?.(true);
    const url = new URL(req.url || '/', 'http://127.0.0.1');
    const pathname = url.pathname.replace(/\/+$/, '') || '/';

    if (pathname === '/health' && req.method === 'GET') {
      sendJson(res, 200, {
        ok: true,
        ready: kernel.ready,
        cliVersion: kernel.cliVersion,
        bootMs: kernel.bootMs,
        h2Connected: transport.h2Connected,
        h2Reconnects: transport.h2Reconnects,
        pool: kernel.poolStats(),
        cache: cache.stats(),
        singleflightCoalesced: singleflight.coalesced,
        modelsActive: catalog.listActive().length,
        modelsDenied: catalog.denied.size,
        lastCatalogRefreshAt: catalog.lastRefreshAt || null,
        totalRequests: stats.totalRequests,
        errors: stats.errors,
        latencyStats: {
          cliPreMs: stats.cliPreMs.summary(),
          gatewayOverheadMs: stats.gatewayOverheadMs.summary(),
          upstreamMs: stats.upstreamMs.summary(),
          cacheHitMs: stats.cacheHitMs.summary(),
        },
      });
      return;
    }

    // All /v1/* and /admin/* routes require constant-time Bearer token auth
    if (!checkAuth(req)) {
      sendOpenAiError(res, 401, 'Invalid or missing Bearer token', 'authentication_error', 'unauthorized');
      return;
    }

    if (pathname === '/v1/models' && req.method === 'GET') {
      sendJson(res, 200, catalog.toOpenAiList());
      return;
    }

    if (pathname.startsWith('/v1/models/') && req.method === 'GET') {
      const id = decodeURIComponent(pathname.slice('/v1/models/'.length));
      const meta = catalog.get(id);
      if (!meta || !meta.entitled || catalog.isDenied(id)) {
        sendOpenAiError(res, 404, `Model '${id}' not found`, 'invalid_request_error', 'model_not_found');
        return;
      }
      sendJson(res, 200, catalog.toOpenAiModel(meta));
      return;
    }

    if (pathname === '/v1/chat/completions' && req.method === 'POST') {
      handleChatCompletions(req, res).catch((err) => {
        log({ event: 'handler_error', error: redactSecrets(err?.message || String(err), [apiKey, token]) });
        if (!res.writableEnded) {
          sendOpenAiError(res, 500, 'Internal gateway error', 'server_error', 'internal_error');
        }
      });
      return;
    }

    if (pathname === '/admin/refresh-models' && req.method === 'POST') {
      readJsonBody(req)
        .catch(() => ({}))
        .then(async (b) => {
          if (b?.clearDenied) catalog.clearDenied();
          const result = await catalog.refreshFromConfig({
            apiKey,
            transport,
            admitUnknown: Boolean(b?.admitUnknown),
          });
          sendJson(res, result.ok ? 200 : 502, result);
        })
        .catch((err) => {
          sendOpenAiError(res, 500, redactSecrets(err.message, [apiKey, token]), 'server_error', 'refresh_failed');
        });
      return;
    }

    sendOpenAiError(res, 404, `Unknown route: ${req.method} ${pathname}`, 'invalid_request_error', 'not_found');
  });

  server.keepAliveTimeout = 65_000;
  server.headersTimeout = 70_000;
  server.requestTimeout = 300_000;

  return { server, stats, cache, singleflight };
}
