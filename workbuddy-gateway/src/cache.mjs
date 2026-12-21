/**
 * Sub-millisecond L1 canonical RAM LRU cache + Singleflight coalescing.
 * Refuses to cache high-temperature, multi-choice, empty, or secret-bearing outputs.
 */
import { createHash } from 'node:crypto';
import { containsSecret } from './protocol.mjs';

export function computeCacheKey(reqSpec) {
  const payload = JSON.stringify({
    v: 1,
    model: reqSpec.model,
    messages: reqSpec.messages,
    tools: reqSpec.tools || null,
    toolChoice: reqSpec.toolChoice ?? null,
    parallelToolCalls: reqSpec.parallelToolCalls ?? null,
    reasoningEffort: reqSpec.reasoningEffort ?? null,
    temperature: reqSpec.temperature ?? null,
    topP: reqSpec.topP ?? null,
    maxTokens: reqSpec.maxTokens,
    stop: reqSpec.stop ?? null,
    seed: reqSpec.seed ?? null,
    responseFormat: reqSpec.responseFormat ?? null,
  });
  return createHash('sha256').update(payload).digest('hex');
}

export function isCacheEligible(reqSpec, headers = {}) {
  const cc = String(headers['cache-control'] || '').toLowerCase();
  if (cc.includes('no-cache') || cc.includes('no-store')) return false;
  if (String(headers['x-workbuddy-no-cache'] || '') === '1') return false;
  if (reqSpec.n !== 1) return false;
  if (reqSpec.temperature !== undefined && reqSpec.temperature > 0.2) return false;
  return true;
}

export class L1ResponseCache {
  constructor({ maxEntries = 512, ttlMs = 300_000, maxValueBytes = 256 * 1024 } = {}) {
    this.maxEntries = Math.max(16, maxEntries);
    this.ttlMs = Math.max(1000, ttlMs);
    this.maxValueBytes = maxValueBytes;
    this.store = new Map();
    this.hits = 0;
    this.misses = 0;
  }

  get(key) {
    const entry = this.store.get(key);
    if (!entry) {
      this.misses += 1;
      return null;
    }
    if (Date.now() > entry.expiresAt) {
      this.store.delete(key);
      this.misses += 1;
      return null;
    }
    // Refresh LRU order
    this.store.delete(key);
    this.store.set(key, entry);
    this.hits += 1;
    return entry.value;
  }

  put(key, completion) {
    if (!completion || typeof completion !== 'object') return false;
    const choice = completion.choices?.[0];
    if (!choice) return false;
    const fr = choice.finish_reason;
    if (fr !== 'stop' && fr !== 'tool_calls') return false;
    const msg = choice.message || {};
    const hasContent = typeof msg.content === 'string' && msg.content.trim().length > 0;
    const hasTools = Array.isArray(msg.tool_calls) && msg.tool_calls.length > 0;
    if (!hasContent && !hasTools) return false;

    const serialized = JSON.stringify(completion);
    if (Buffer.byteLength(serialized, 'utf8') > this.maxValueBytes) return false;
    if (containsSecret(serialized)) return false;

    this.store.delete(key);
    this.store.set(key, {
      expiresAt: Date.now() + this.ttlMs,
      value: completion,
    });
    while (this.store.size > this.maxEntries) {
      const oldestKey = this.store.keys().next().value;
      this.store.delete(oldestKey);
    }
    return true;
  }

  clear() {
    const n = this.store.size;
    this.store.clear();
    return n;
  }

  stats() {
    const total = this.hits + this.misses;
    return {
      size: this.store.size,
      maxEntries: this.maxEntries,
      hits: this.hits,
      misses: this.misses,
      hitRate: total > 0 ? +(this.hits / total).toFixed(4) : 0,
    };
  }
}

export class Singleflight {
  constructor() {
    this.inFlight = new Map();
    this.coalesced = 0;
  }

  /**
   * Run `fn` once per key; concurrent callers with the same key share the promise.
   */
  run(key, fn) {
    const existing = this.inFlight.get(key);
    if (existing) {
      this.coalesced += 1;
      return { promise: existing, leader: false };
    }
    const promise = Promise.resolve()
      .then(fn)
      .finally(() => {
        if (this.inFlight.get(key) === promise) {
          this.inFlight.delete(key);
        }
      });
    this.inFlight.set(key, promise);
    return { promise, leader: true };
  }
}
