/**
 * Persistent multiplexed HTTP/2 upstream pool with 25s PING heartbeat,
 * automatic reconnect, abort cancellation, HTTP/1.1 Keep-Alive fallback,
 * and plain HTTP loopback support for offline tests & benchmarks.
 */
import http from 'node:http';
import https from 'node:https';
import http2 from 'node:http2';
import { performance } from 'node:perf_hooks';

const HOP_BY_HOP = new Set([
  'host',
  'connection',
  'keep-alive',
  'proxy-connection',
  'transfer-encoding',
  'upgrade',
  'content-length',
]);

export class UpstreamTransport {
  constructor({
    origin = 'https://www.codebuddy.ai',
    pingIntervalMs = 25_000,
    requestTimeoutMs = 120_000,
    preferHttp2 = true,
  } = {}) {
    this.origin = origin.replace(/\/+$/, '');
    this.url = new URL(this.origin);
    this.isHttps = this.url.protocol === 'https:';
    this.pingIntervalMs = pingIntervalMs;
    this.requestTimeoutMs = requestTimeoutMs;
    this.preferHttp2 = preferHttp2 && this.isHttps;

    this.h1HttpsAgent = new https.Agent({
      keepAlive: true,
      keepAliveMsecs: 30_000,
      maxSockets: 32,
      scheduling: 'fifo',
    });
    this.h1HttpAgent = new http.Agent({
      keepAlive: true,
      keepAliveMsecs: 30_000,
      maxSockets: 32,
      scheduling: 'fifo',
    });

    this.h2Session = null;
    this.pingTimer = null;
    this.closed = false;
    this.h2Reconnects = 0;
  }

  get h2Connected() {
    return Boolean(this.h2Session && !this.h2Session.closed && !this.h2Session.destroyed);
  }

  connect() {
    if (!this.preferHttp2 || this.closed) return null;
    if (this.h2Connected) return this.h2Session;

    const session = http2.connect(this.origin);
    session.on('error', () => {
      if (this.h2Session === session) this.h2Session = null;
    });
    session.on('goaway', () => {
      if (this.h2Session === session) this.h2Session = null;
      this.h2Reconnects += 1;
    });
    session.on('close', () => {
      if (this.h2Session === session) this.h2Session = null;
    });
    this.h2Session = session;

    if (!this.pingTimer && this.pingIntervalMs > 0) {
      this.pingTimer = setInterval(() => {
        if (this.closed) return;
        const s = this.h2Session;
        if (!s || s.closed || s.destroyed) {
          this.connect();
          return;
        }
        try {
          s.ping((err) => {
            if (err && this.h2Session === s) {
              try { s.destroy(); } catch {}
              this.h2Session = null;
            }
          });
        } catch {
          if (this.h2Session === s) this.h2Session = null;
        }
      }, this.pingIntervalMs);
      this.pingTimer.unref?.();
    }
    return session;
  }

  /**
   * Stream a POST request over persistent H2 (with automatic H1 keep-alive fallback).
   */
  postStream(reqPath, headers, bodyBuf, { onHeaders, onData, onEnd, onError, signal, timeoutMs } = {}) {
    const effectiveTimeout = timeoutMs || this.requestTimeoutMs;
    if (this.preferHttp2) {
      try {
        const session = this.connect();
        if (session && !session.closed && !session.destroyed) {
          return this.#postViaH2(session, reqPath, headers, bodyBuf, {
            onHeaders,
            onData,
            onEnd,
            onError,
            signal,
            timeoutMs: effectiveTimeout,
          });
        }
      } catch {
        // Fall through to H1 keep-alive
      }
    }
    return this.#postViaH1(reqPath, headers, bodyBuf, {
      onHeaders,
      onData,
      onEnd,
      onError,
      signal,
      timeoutMs: effectiveTimeout,
    });
  }

  #postViaH2(session, reqPath, headers, bodyBuf, { onHeaders, onData, onEnd, onError, signal, timeoutMs }) {
    const t0 = performance.now();
    const h2Headers = {
      ':method': 'POST',
      ':path': reqPath,
    };
    for (const [k, v] of Object.entries(headers || {})) {
      if (v === undefined || v === null) continue;
      const lk = k.toLowerCase();
      if (HOP_BY_HOP.has(lk) || lk.startsWith(':')) continue;
      h2Headers[lk] = Array.isArray(v) ? v.join(', ') : String(v);
    }
    h2Headers['content-length'] = String(bodyBuf.length);

    let stream;
    try {
      stream = session.request(h2Headers);
    } catch {
      return this.#postViaH1(reqPath, headers, bodyBuf, { onHeaders, onData, onEnd, onError, signal, timeoutMs });
    }

    let settled = false;
    let headersReceived = false;
    const finishErr = (err) => {
      if (settled) return;
      settled = true;
      cleanup();
      onError?.(err, { transport: 'h2', upstreamMs: +(performance.now() - t0).toFixed(2) });
    };

    const onAbort = () => {
      if (settled) return;
      settled = true;
      cleanup();
      try { stream.close(http2.constants.NGHTTP2_CANCEL); } catch {}
    };

    const timer = setTimeout(() => {
      if (settled) return;
      try { stream.close(http2.constants.NGHTTP2_CANCEL); } catch {}
      finishErr(new Error(`Upstream H2 request timed out after ${timeoutMs}ms`));
    }, timeoutMs);
    timer.unref?.();

    const cleanup = () => {
      clearTimeout(timer);
      if (signal) signal.removeEventListener('abort', onAbort);
    };

    if (signal) {
      if (signal.aborted) {
        onAbort();
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });
    }

    stream.on('response', (resHeaders) => {
      if (settled) return;
      headersReceived = true;
      const status = Number(resHeaders[':status'] || 502);
      onHeaders?.(status, resHeaders, {
        transport: 'h2',
        headersMs: +(performance.now() - t0).toFixed(2),
      });
    });

    stream.on('data', (chunk) => {
      if (settled) return;
      onData?.(chunk);
    });

    stream.on('end', () => {
      if (settled) return;
      settled = true;
      cleanup();
      onEnd?.({
        transport: 'h2',
        upstreamMs: +(performance.now() - t0).toFixed(2),
      });
    });

    stream.on('error', (err) => {
      // If H2 failed before any response headers arrived, transparently retry once on H1 keep-alive.
      if (!headersReceived && !settled && !signal?.aborted) {
        settled = true;
        cleanup();
        if (this.h2Session === session) this.h2Session = null;
        this.#postViaH1(reqPath, headers, bodyBuf, { onHeaders, onData, onEnd, onError, signal, timeoutMs });
        return;
      }
      finishErr(err);
    });

    stream.end(bodyBuf);
  }

  #postViaH1(reqPath, headers, bodyBuf, { onHeaders, onData, onEnd, onError, signal, timeoutMs }) {
    const t0 = performance.now();
    const outHeaders = {};
    for (const [k, v] of Object.entries(headers || {})) {
      if (v === undefined || v === null) continue;
      const lk = k.toLowerCase();
      if (lk === 'host' || lk === 'connection' || lk === 'transfer-encoding' || lk === 'content-length') continue;
      outHeaders[k] = v;
    }
    outHeaders['Content-Length'] = String(bodyBuf.length);

    const mod = this.isHttps ? https : http;
    const req = mod.request({
      protocol: this.url.protocol,
      hostname: this.url.hostname,
      port: this.url.port || (this.isHttps ? 443 : 80),
      path: reqPath,
      method: 'POST',
      headers: outHeaders,
      agent: this.isHttps ? this.h1HttpsAgent : this.h1HttpAgent,
    });

    let settled = false;
    const cleanup = () => {
      clearTimeout(timer);
      if (signal) signal.removeEventListener('abort', onAbort);
    };
    const finishErr = (err) => {
      if (settled) return;
      settled = true;
      cleanup();
      onError?.(err, { transport: 'h1', upstreamMs: +(performance.now() - t0).toFixed(2) });
    };
    const onAbort = () => {
      if (settled) return;
      settled = true;
      cleanup();
      req.destroy();
    };
    const timer = setTimeout(() => {
      if (settled) return;
      req.destroy();
      finishErr(new Error(`Upstream H1 request timed out after ${timeoutMs}ms`));
    }, timeoutMs);
    timer.unref?.();

    if (signal) {
      if (signal.aborted) {
        onAbort();
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });
    }

    req.on('socket', (sock) => sock.setNoDelay?.(true));
    req.on('response', (res) => {
      if (settled) return;
      onHeaders?.(res.statusCode || 502, res.headers, {
        transport: 'h1',
        headersMs: +(performance.now() - t0).toFixed(2),
      });
      res.on('data', (chunk) => {
        if (!settled) onData?.(chunk);
      });
      res.on('end', () => {
        if (settled) return;
        settled = true;
        cleanup();
        onEnd?.({
          transport: 'h1',
          upstreamMs: +(performance.now() - t0).toFixed(2),
        });
      });
      res.on('error', finishErr);
    });
    req.on('error', finishErr);
    req.end(bodyBuf);
  }

  /**
   * Perform a GET JSON request (e.g. /v3/config) over the hot H2 connection.
   */
  getJson(reqPath, headers = {}, timeoutMs = 8000) {
    return new Promise((resolve, reject) => {
      if (this.preferHttp2) {
        try {
          const session = this.connect();
          if (session && !session.closed && !session.destroyed) {
            const h2Headers = { ':method': 'GET', ':path': reqPath };
            for (const [k, v] of Object.entries(headers)) {
              h2Headers[k.toLowerCase()] = String(v);
            }
            const stream = session.request(h2Headers);
            let status = 0;
            const chunks = [];
            const timer = setTimeout(() => {
              try { stream.close(http2.constants.NGHTTP2_CANCEL); } catch {}
              reject(new Error(`GET ${reqPath} timed out after ${timeoutMs}ms`));
            }, timeoutMs);
            timer.unref?.();
            stream.on('response', (hdrs) => { status = Number(hdrs[':status'] || 0); });
            stream.on('data', (c) => chunks.push(c));
            stream.on('end', () => {
              clearTimeout(timer);
              resolve({ status, body: Buffer.concat(chunks).toString('utf8') });
            });
            stream.on('error', (err) => {
              clearTimeout(timer);
              reject(err);
            });
            stream.end();
            return;
          }
        } catch {
          // Fall through to H1
        }
      }

      const mod = this.isHttps ? https : http;
      const req = mod.request({
        protocol: this.url.protocol,
        hostname: this.url.hostname,
        port: this.url.port || (this.isHttps ? 443 : 80),
        path: reqPath,
        method: 'GET',
        headers,
        agent: this.isHttps ? this.h1HttpsAgent : this.h1HttpAgent,
      }, (res) => {
        const chunks = [];
        res.on('data', (c) => chunks.push(c));
        res.on('end', () => {
          clearTimeout(timer);
          resolve({ status: res.statusCode || 0, body: Buffer.concat(chunks).toString('utf8') });
        });
      });
      const timer = setTimeout(() => {
        req.destroy();
        reject(new Error(`GET ${reqPath} timed out after ${timeoutMs}ms`));
      }, timeoutMs);
      timer.unref?.();
      req.on('error', (err) => {
        clearTimeout(timer);
        reject(err);
      });
      req.end();
    });
  }

  close() {
    this.closed = true;
    if (this.pingTimer) {
      clearInterval(this.pingTimer);
      this.pingTimer = null;
    }
    if (this.h2Session) {
      try { this.h2Session.close(); } catch {}
      this.h2Session = null;
    }
    this.h1HttpsAgent.destroy();
    this.h1HttpAgent.destroy();
  }
}
