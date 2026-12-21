/**
 * Verified WorkBuddy / CodeBuddy model catalog + live /v3/config discovery
 * and dynamic entitlement filtering (evicts 11158/11102 models cleanly).
 */

export const DEFAULT_MODEL = 'deepseek-v4.1-flash';

export const SEED_MODELS = Object.freeze({
  'deepseek-v4.1-flash': Object.freeze({
    id: 'deepseek-v4.1-flash',
    name: 'DeepSeek V4.1 Flash · WorkBuddy CLI In-Process H2',
    context_length: 1_000_000,
    max_output_tokens: 128_000,
    reasoning_efforts: ['low', 'high', 'max'],
    default_effort: 'high',
    input_modalities: ['text', 'image'],
    supports_reasoning: true,
    entitled: true,
  }),
  'minimax-m3.1-flash': Object.freeze({
    id: 'minimax-m3.1-flash',
    name: 'MiniMax M3.1 Flash · WorkBuddy CLI In-Process H2',
    context_length: 1_000_000,
    max_output_tokens: 128_000,
    reasoning_efforts: ['low', 'medium', 'high', 'xhigh', 'max'],
    default_effort: 'high',
    input_modalities: ['text', 'image'],
    supports_reasoning: true,
    entitled: true,
  }),
  'glm-5.3-flash': Object.freeze({
    id: 'glm-5.3-flash',
    name: 'GLM 5.3 Flash · WorkBuddy CLI In-Process H2',
    context_length: 1_000_000,
    max_output_tokens: 32_000,
    reasoning_efforts: ['low', 'high', 'max'],
    default_effort: 'high',
    input_modalities: ['text'],
    supports_reasoning: true,
    entitled: true,
  }),
  'glm-5.3': Object.freeze({
    id: 'glm-5.3',
    name: 'GLM 5.3 · WorkBuddy CLI In-Process H2',
    context_length: 1_000_000,
    max_output_tokens: 48_000,
    reasoning_efforts: ['low', 'high', 'max'],
    default_effort: 'high',
    input_modalities: ['text'],
    supports_reasoning: true,
    entitled: true,
  }),
  'glm-5.2': Object.freeze({
    id: 'glm-5.2',
    name: 'GLM 5.2 · WorkBuddy CLI In-Process H2',
    context_length: 1_000_000,
    max_output_tokens: 48_000,
    reasoning_efforts: ['high', 'xhigh'],
    default_effort: 'high',
    input_modalities: ['text'],
    supports_reasoning: true,
    entitled: true,
  }),
  'kimi-k3': Object.freeze({
    id: 'kimi-k3',
    name: 'Kimi K3 · WorkBuddy CLI In-Process H2',
    context_length: 1_000_000,
    max_output_tokens: 32_000,
    reasoning_efforts: [],
    default_effort: null,
    input_modalities: ['text', 'image'],
    supports_reasoning: true,
    entitled: true,
  }),
  'deepseek-v4.1-flash-sg': Object.freeze({
    id: 'deepseek-v4.1-flash-sg',
    name: 'DeepSeek V4.1 Flash SG · WorkBuddy CLI In-Process H2',
    context_length: 1_000_000,
    max_output_tokens: 128_000,
    reasoning_efforts: ['low', 'high', 'max'],
    default_effort: 'high',
    input_modalities: ['text', 'image'],
    supports_reasoning: true,
    entitled: true,
  }),
  'fast-model': Object.freeze({
    id: 'fast-model',
    name: 'Fast · WorkBuddy CLI In-Process H2',
    context_length: 200_000,
    max_output_tokens: 32_000,
    reasoning_efforts: [],
    default_effort: null,
    input_modalities: ['text', 'image'],
    supports_reasoning: true,
    entitled: true,
  }),
  'balanced-model': Object.freeze({
    id: 'balanced-model',
    name: 'Balanced · WorkBuddy CLI In-Process H2',
    context_length: 256_000,
    max_output_tokens: 32_000,
    reasoning_efforts: [],
    default_effort: null,
    input_modalities: ['text', 'image'],
    supports_reasoning: true,
    entitled: true,
  }),
  'default-model': Object.freeze({
    id: 'default-model',
    name: 'Auto · WorkBuddy CLI In-Process H2',
    context_length: 176_000,
    max_output_tokens: 24_000,
    reasoning_efforts: [],
    default_effort: null,
    input_modalities: ['text', 'image'],
    supports_reasoning: false,
    entitled: true,
  }),
});

const EFFORT_LADDER = ['low', 'medium', 'high', 'xhigh', 'max'];
const KNOWN_VALID_EFFORTS = new Set(EFFORT_LADDER);
const MEDIA_ONLY_MODELS = new Set(['hy-image-3.5', 'kling-video-v3']);

function positiveInt(v, fallback) {
  return Number.isSafeInteger(v) && v > 0 ? v : fallback;
}

export class ModelCatalog {
  constructor({ cliVersion = '2.191.3', configOrigin = 'https://www.workbuddy.ai' } = {}) {
    this.cliVersion = cliVersion;
    this.configOrigin = configOrigin.replace(/\/+$/, '');
    this.created = Math.floor(Date.now() / 1000);
    this.models = new Map();
    this.denied = new Map(); // modelId -> { code, reason, until }
    this.lastRefreshAt = 0;
    this.lastRefreshError = null;
    for (const [id, meta] of Object.entries(SEED_MODELS)) {
      this.models.set(id, { ...meta, reasoning_efforts: [...meta.reasoning_efforts], input_modalities: [...meta.input_modalities] });
    }
  }

  get(modelId) {
    return this.models.get(modelId) || null;
  }

  isDenied(modelId) {
    const entry = this.denied.get(modelId);
    if (!entry) return false;
    if (Date.now() > entry.until) {
      this.denied.delete(modelId);
      return false;
    }
    return true;
  }

  markDenied(modelId, code, reason, ttlMs = 15 * 60_000) {
    this.denied.set(modelId, { code, reason, until: Date.now() + ttlMs });
  }

  clearDenied() {
    this.denied.clear();
  }

  listActive() {
    const out = [];
    for (const meta of this.models.values()) {
      if (!meta.entitled) continue;
      if (this.isDenied(meta.id)) continue;
      out.push(meta);
    }
    return out;
  }

  toOpenAiModel(meta) {
    return {
      id: meta.id,
      object: 'model',
      created: this.created,
      owned_by: 'workbuddy-cli',
      name: meta.name,
      context_length: meta.context_length,
      max_input_tokens: meta.context_length,
      max_output_tokens: meta.max_output_tokens,
      input_modalities: meta.input_modalities,
      supports_reasoning: Boolean(meta.supports_reasoning),
      reasoning_efforts: meta.reasoning_efforts.map((v) => ({
        value: v,
        default: v === meta.default_effort,
      })),
    };
  }

  toOpenAiList() {
    return {
      object: 'list',
      data: this.listActive().map((m) => this.toOpenAiModel(m)),
    };
  }

  clampEffort(modelId, requested) {
    const meta = this.get(modelId);
    if (!meta || !Array.isArray(meta.reasoning_efforts) || meta.reasoning_efforts.length === 0) {
      return null;
    }
    if (!requested || typeof requested !== 'string') return null;
    const norm = requested.trim().toLowerCase();
    if (norm === 'none' || norm === 'off') return null;
    if (norm === 'minimal') return meta.reasoning_efforts[0];
    if (norm === 'ultra' || norm === 'persistent') return meta.reasoning_efforts[meta.reasoning_efforts.length - 1];
    if (meta.reasoning_efforts.includes(norm)) return norm;
    const reqIdx = EFFORT_LADDER.indexOf(norm);
    if (reqIdx < 0) return meta.default_effort || meta.reasoning_efforts[0];
    // Find nearest supported effort at or below requested, else lowest supported
    for (let i = reqIdx; i >= 0; i -= 1) {
      if (meta.reasoning_efforts.includes(EFFORT_LADDER[i])) return EFFORT_LADDER[i];
    }
    return meta.reasoning_efforts[0];
  }

  /**
   * Fetch live /v3/config metadata from WorkBuddy.
   * Updates metadata (context/output/efforts) for known models and records
   * newly discovered models as non-entitled unless `admitUnknown` is true
   * (so unverified personal_free_user-blocked Pro models aren't advertised
   * until explicitly probed or verified).
   */
  async refreshFromConfig({ apiKey, transport, admitUnknown = false, timeoutMs = 8000 } = {}) {
    if (!apiKey) return { ok: false, error: 'missing_api_key' };
    try {
      const headers = {
        'x-api-key': apiKey,
        'user-agent': `CLI/${this.cliVersion} CodeBuddy/${this.cliVersion}`,
        accept: 'application/json',
      };
      let status;
      let text;
      if (transport && typeof transport.getJson === 'function') {
        const res = await transport.getJson('/v3/config', headers, timeoutMs);
        status = res.status;
        text = res.body;
      } else {
        const res = await fetch(`${this.configOrigin}/v3/config`, {
          method: 'GET',
          headers,
          signal: AbortSignal.timeout(timeoutMs),
        });
        status = res.status;
        text = await res.text();
      }
      if (status !== 200) {
        this.lastRefreshError = `HTTP ${status}`;
        return { ok: false, status };
      }
      const parsed = JSON.parse(text);
      const data = parsed?.data;
      if (!data || !Array.isArray(data.models)) {
        this.lastRefreshError = 'invalid_config_shape';
        return { ok: false, error: 'invalid_config_shape' };
      }
      const cliAgent = Array.isArray(data.agents)
        ? data.agents.find((a) => a && a.name === 'cli')
        : null;
      const cliAllow = cliAgent && Array.isArray(cliAgent.models) ? new Set(cliAgent.models) : null;

      let updated = 0;
      for (const row of data.models) {
        const id = typeof row?.id === 'string' ? row.id.trim() : '';
        if (!id || id.startsWith('custom:') || MEDIA_ONLY_MODELS.has(id)) continue;
        if (cliAllow && !cliAllow.has(id)) continue;

        const rawEfforts = Array.isArray(row?.reasoning?.supportedEfforts)
          ? row.reasoning.supportedEfforts
          : Array.isArray(row?.supportedEfforts)
            ? row.supportedEfforts
            : [];
        const efforts = rawEfforts.filter((e) => typeof e === 'string' && KNOWN_VALID_EFFORTS.has(e));
        const existing = this.models.get(id);
        const contextLen = positiveInt(row.maxInputTokens, existing?.context_length || 200_000);
        const maxOut = positiveInt(row.maxOutputTokens, existing?.max_output_tokens || 32_000);
        const isGlm = id.startsWith('glm-');
        const modalities = row.supportsImages === true && !isGlm ? ['text', 'image'] : ['text'];

        if (existing) {
          existing.context_length = contextLen;
          existing.max_output_tokens = maxOut;
          if (efforts.length > 0) existing.reasoning_efforts = efforts;
          existing.input_modalities = modalities;
          existing.supports_reasoning = Boolean(row.supportsReasoning ?? existing.supports_reasoning);
          updated += 1;
        } else if (admitUnknown) {
          this.models.set(id, {
            id,
            name: `${row.name || id} · WorkBuddy CLI In-Process H2`,
            context_length: contextLen,
            max_output_tokens: maxOut,
            reasoning_efforts: efforts,
            default_effort: efforts.includes('high') ? 'high' : (efforts[0] || null),
            input_modalities: modalities,
            supports_reasoning: Boolean(row.supportsReasoning),
            entitled: true,
          });
          updated += 1;
        }
      }
      this.lastRefreshAt = Date.now();
      this.lastRefreshError = null;
      return { ok: true, updated, active: this.listActive().length };
    } catch (err) {
      this.lastRefreshError = err?.message || 'refresh_error';
      return { ok: false, error: this.lastRefreshError };
    }
  }
}
