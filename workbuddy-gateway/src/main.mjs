#!/usr/bin/env node
/**
 * WorkBuddy CLI Gateway entrypoint.
 * Boots the official @tencent-ai/codebuddy-code/server in-process kernel,
 * pre-warms resident sessions + persistent HTTP/2 upstream pool, and serves
 * OpenAI-compatible /v1 endpoints on loopback.
 */
import fs from 'node:fs';
import { ModelCatalog } from './catalog.mjs';
import { UpstreamTransport } from './transport.mjs';
import { WorkBuddyCliKernel } from './kernel.mjs';
import { createGatewayServer } from './server.mjs';

function readInt(name, fallback, min, max) {
  const raw = process.env[name];
  if (raw === undefined || raw === '') return fallback;
  const v = Number(raw);
  if (!Number.isInteger(v) || v < min || v > max) {
    throw new Error(`Invalid integer env ${name}=${raw}`);
  }
  return v;
}

const log = (entry) => {
  process.stdout.write(`${JSON.stringify({ ts: new Date().toISOString(), ...entry })}\n`);
};

const host = process.env.GATEWAY_HOST || '127.0.0.1';
const port = readInt('GATEWAY_PORT', 18796, 1, 65535);
const poolSize = readInt('GATEWAY_POOL_SIZE', 4, 1, 16);
const maxSlots = readInt('GATEWAY_MAX_SLOTS', 16, poolSize, 64);
const upstreamOrigin = process.env.UPSTREAM_ORIGIN || 'https://www.codebuddy.ai';
const configOrigin = process.env.CONFIG_ORIGIN || 'https://www.workbuddy.ai';
const tokenFile = process.env.GATEWAY_TOKEN_FILE;

if (!tokenFile) {
  throw new Error('GATEWAY_TOKEN_FILE is required');
}
const token = fs.readFileSync(tokenFile, 'utf8').trim();
if (token.length < 32) {
  throw new Error('Gateway token must be at least 32 characters');
}

const apiKey = (process.env.CODEBUDDY_API_KEY || '').trim();
if (!apiKey) {
  throw new Error('CODEBUDDY_API_KEY is required (provide via systemd EnvironmentFile)');
}

const transport = new UpstreamTransport({
  origin: upstreamOrigin,
  pingIntervalMs: 25_000,
  requestTimeoutMs: 120_000,
});

const kernel = new WorkBuddyCliKernel({
  apiKey,
  transport,
  serverModulePath: process.env.CODEBUDDY_SERVER_MODULE || undefined,
  poolSize,
  maxSlots,
});

await kernel.start();

const catalog = new ModelCatalog({
  cliVersion: kernel.cliVersion,
  configOrigin,
});

// Non-blocking initial /v3/config metadata refresh + 15m periodic refresh
catalog.refreshFromConfig({ apiKey, transport }).then((r) => {
  log({ event: 'catalog_refresh', ...r });
}).catch(() => {});

const refreshTimer = setInterval(() => {
  catalog.refreshFromConfig({ apiKey, transport }).catch(() => {});
}, 15 * 60_000);
refreshTimer.unref?.();

const { server } = createGatewayServer({
  token,
  catalog,
  kernel,
  transport,
  apiKey,
  log,
});

server.on('error', (err) => {
  log({ event: 'server_error', code: err.code || 'unknown', message: err.message });
  process.exitCode = 1;
});

server.listen(port, host, () => {
  log({
    event: 'listening',
    host,
    port,
    cliVersion: kernel.cliVersion,
    bootMs: kernel.bootMs,
    pool: kernel.poolStats(),
    h2Connected: transport.h2Connected,
    modelsActive: catalog.listActive().length,
  });
});

let stopping = false;
async function shutdown(signal) {
  if (stopping) return;
  stopping = true;
  log({ event: 'shutdown', signal });
  clearInterval(refreshTimer);
  server.close();
  server.closeAllConnections?.();
  await kernel.stop();
  transport.close();
  process.exit(0);
}

process.on('SIGINT', () => { void shutdown('SIGINT'); });
process.on('SIGTERM', () => { void shutdown('SIGTERM'); });
