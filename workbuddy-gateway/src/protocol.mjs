/**
 * OpenAI Chat Completions protocol normalization, SSE stream sanitization,
 * non-streaming aggregation, and secret redaction for WorkBuddy CLI Gateway.
 */

const VALID_ROLES = new Set(['system', 'developer', 'user', 'assistant', 'tool']);
const DEFAULT_SYSTEM_PROMPT = 'You are a helpful assistant.';

const SECRET_RE = /(sk-[A-Za-z0-9_-]{12,}|Bearer\s+[A-Za-z0-9._-]{16,}|ghp_[A-Za-z0-9]{20,}|xox[baprs]-[A-Za-z0-9-]{16,}|eyJ[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,})/gi;

export class GatewayHttpError extends Error {
  constructor(status, code, message, type = 'invalid_request_error') {
    super(message);
    this.status = status;
    this.code = code;
    this.type = type;
  }
}

export function redactSecrets(text, extraSecrets = []) {
  let out = String(text ?? '');
  for (const s of extraSecrets) {
    if (typeof s === 'string' && s.length >= 8) {
      out = out.split(s).join('<REDACTED>');
    }
  }
  return out.replace(SECRET_RE, '<REDACTED>');
}

export function containsSecret(text) {
  SECRET_RE.lastIndex = 0;
  return SECRET_RE.test(String(text ?? ''));
}

function normalizeContentPart(part) {
  if (!part || typeof part !== 'object') return null;
  if (part.type === 'text' || part.type === 'input_text' || part.type === 'output_text') {
    return { type: 'text', text: String(part.text ?? '') };
  }
  if (part.type === 'image_url' && part.image_url) {
    const url = typeof part.image_url === 'string' ? part.image_url : part.image_url.url;
    if (typeof url === 'string' && url) {
      const img = { url };
      if (part.image_url.detail) img.detail = part.image_url.detail;
      return { type: 'image_url', image_url: img };
    }
  }
  if (part.type === 'input_image' && typeof part.image_url === 'string') {
    return { type: 'image_url', image_url: { url: part.image_url } };
  }
  return part;
}

function flattenTextContent(content) {
  if (typeof content === 'string') return content;
  if (Array.isArray(content)) {
    return content
      .filter((p) => p && typeof p === 'object' && (p.type === 'text' || p.type === 'input_text' || p.type === 'output_text'))
      .map((p) => String(p.text ?? ''))
      .join('\n');
  }
  return content == null ? '' : String(content);
}

/**
 * Normalize OpenAI messages for WorkBuddy /v2/chat/completions:
 * - Maps role "developer" -> "system".
 * - Enforces WorkBuddy 11128 invariant: messages[0].role MUST be "system".
 * - Preserves multimodal user content, assistant tool_calls, reasoning_content, and tool results.
 */
export function normalizeMessages(rawMessages) {
  if (!Array.isArray(rawMessages) || rawMessages.length === 0) {
    throw new GatewayHttpError(400, 'missing_messages', "'messages' must be a non-empty array");
  }

  const normalized = [];
  for (const m of rawMessages) {
    if (!m || typeof m !== 'object' || !VALID_ROLES.has(m.role)) {
      throw new GatewayHttpError(400, 'invalid_message_role', `Unsupported message role: ${String(m?.role)}`);
    }
    const role = m.role === 'developer' ? 'system' : m.role;
    if (role === 'system') {
      const text = flattenTextContent(m.content).trim();
      if (text) {
        normalized.push({ role: 'system', content: text });
      }
      continue;
    }
    if (role === 'user') {
      if (typeof m.content === 'string') {
        normalized.push({ role: 'user', content: m.content });
      } else if (Array.isArray(m.content)) {
        const parts = m.content.map(normalizeContentPart).filter(Boolean);
        const allText = parts.every((p) => p.type === 'text');
        normalized.push({
          role: 'user',
          content: allText ? parts.map((p) => p.text).join('\n') : parts,
        });
      } else {
        normalized.push({ role: 'user', content: String(m.content ?? '') });
      }
      continue;
    }
    if (role === 'tool') {
      normalized.push({
        role: 'tool',
        tool_call_id: String(m.tool_call_id ?? ''),
        content: typeof m.content === 'string' ? m.content : flattenTextContent(m.content),
      });
      continue;
    }
    // assistant
    const msg = {
      role: 'assistant',
      content: m.content == null
        ? (Array.isArray(m.tool_calls) && m.tool_calls.length > 0 ? null : '')
        : (typeof m.content === 'string' ? m.content : flattenTextContent(m.content)),
    };
    if (typeof m.reasoning_content === 'string' && m.reasoning_content.length > 0) {
      msg.reasoning_content = m.reasoning_content;
    }
    if (Array.isArray(m.tool_calls) && m.tool_calls.length > 0) {
      msg.tool_calls = m.tool_calls;
    }
    normalized.push(msg);
  }

  if (normalized.length === 0) {
    throw new GatewayHttpError(400, 'missing_messages', 'At least one non-empty message is required');
  }

  // Enforce messages[0].role === "system" (WorkBuddy 11128 channel verification)
  if (normalized[0].role !== 'system') {
    normalized.unshift({ role: 'system', content: DEFAULT_SYSTEM_PROMPT });
  } else if (!normalized[0].content || !normalized[0].content.trim()) {
    normalized[0].content = DEFAULT_SYSTEM_PROMPT;
  }

  return normalized;
}

export function normalizeChatRequest(body, catalog) {
  if (!body || typeof body !== 'object' || Array.isArray(body)) {
    throw new GatewayHttpError(400, 'invalid_json', 'Request body must be a JSON object');
  }

  const requestedModel = typeof body.model === 'string' && body.model.trim()
    ? body.model.trim()
    : 'deepseek-v4.1-flash';

  const modelMeta = catalog.get(requestedModel);
  if (catalog.isDenied(requestedModel)) {
    throw new GatewayHttpError(400, 'model_not_entitled', `Model '${requestedModel}' is not entitled on this WorkBuddy account`);
  }

  const messages = normalizeMessages(body.messages);
  const stream = body.stream === true;
  const maxCap = modelMeta?.max_output_tokens || 32_000;
  const rawMax = body.max_completion_tokens ?? body.max_tokens;
  let maxTokens = maxCap;
  if (rawMax !== undefined && rawMax !== null) {
    const n = Number(rawMax);
    if (!Number.isFinite(n) || n < 1) {
      throw new GatewayHttpError(400, 'invalid_max_tokens', 'max_tokens must be a positive integer');
    }
    maxTokens = Math.max(1, Math.min(Math.floor(n), maxCap));
  }

  const rawEffort = body.reasoning_effort ?? body.reasoning?.effort ?? null;
  const reasoningEffort = rawEffort ? catalog.clampEffort(requestedModel, String(rawEffort)) : null;

  let tools = Array.isArray(body.tools) && body.tools.length > 0 ? body.tools : undefined;
  let toolChoice = body.tool_choice;
  if (toolChoice === 'none') {
    tools = undefined;
    toolChoice = undefined;
  }

  const temperature = typeof body.temperature === 'number' && Number.isFinite(body.temperature)
    ? body.temperature
    : undefined;
  const topP = typeof body.top_p === 'number' && Number.isFinite(body.top_p)
    ? body.top_p
    : undefined;

  return {
    model: requestedModel,
    messages,
    stream,
    includeUsage: body.stream_options?.include_usage !== false,
    maxTokens,
    reasoningEffort,
    tools,
    toolChoice,
    parallelToolCalls: typeof body.parallel_tool_calls === 'boolean' ? body.parallel_tool_calls : undefined,
    temperature,
    topP,
    stop: body.stop,
    seed: Number.isInteger(body.seed) ? body.seed : undefined,
    responseFormat: body.response_format,
    n: Number.isInteger(body.n) ? body.n : 1,
    user: typeof body.user === 'string' ? body.user : undefined,
  };
}

/**
 * Merge caller's normalized OpenAI request into the official CLI's outgoing body.
 */
export function buildUpstreamBody(nativeBody, reqSpec) {
  const out = {
    ...(nativeBody && typeof nativeBody === 'object' ? nativeBody : {}),
    model: reqSpec.model,
    messages: reqSpec.messages,
    max_tokens: reqSpec.maxTokens,
    stream: true,
    stream_options: { include_usage: true },
  };
  delete out.max_completion_tokens;
  delete out.tools;
  delete out.tool_choice;
  delete out.parallel_tool_calls;
  delete out.reasoning_effort;

  if (reqSpec.reasoningEffort) {
    out.reasoning_effort = reqSpec.reasoningEffort;
  }
  if (reqSpec.tools && reqSpec.tools.length > 0) {
    out.tools = reqSpec.tools;
    if (reqSpec.toolChoice !== undefined) {
      out.tool_choice = reqSpec.toolChoice;
    }
    if (reqSpec.parallelToolCalls !== undefined) {
      out.parallel_tool_calls = reqSpec.parallelToolCalls;
    }
  }
  if (reqSpec.temperature !== undefined) out.temperature = reqSpec.temperature;
  if (reqSpec.topP !== undefined) out.top_p = reqSpec.topP;
  if (reqSpec.stop !== undefined) out.stop = reqSpec.stop;
  if (reqSpec.seed !== undefined) out.seed = reqSpec.seed;
  if (reqSpec.responseFormat !== undefined) out.response_format = reqSpec.responseFormat;
  return out;
}

/**
 * Sanitize a single parsed OpenAI chat.completion.chunk from WorkBuddy upstream:
 * - Converts finish_reason: "" -> null
 * - Drops empty tool_calls: [], function_call: null, extra_fields: null, refusal: ""
 * - Preserves reasoning_content, content, tool_calls, usage, role
 */
export function sanitizeChunk(chunk, fallbackModel) {
  if (!chunk || typeof chunk !== 'object') return null;
  if (chunk.error) return chunk;

  const out = {
    id: chunk.id || 'chatcmpl-wb',
    object: chunk.object || 'chat.completion.chunk',
    created: Number.isInteger(chunk.created) ? chunk.created : Math.floor(Date.now() / 1000),
    model: chunk.model || fallbackModel || 'workbuddy-cli',
    choices: [],
  };

  if (Array.isArray(chunk.choices)) {
    for (const ch of chunk.choices) {
      if (!ch || typeof ch !== 'object') continue;
      const rawDelta = ch.delta && typeof ch.delta === 'object' ? ch.delta : {};
      const delta = {};
      if (typeof rawDelta.role === 'string' && rawDelta.role) {
        delta.role = rawDelta.role;
      }
      if (typeof rawDelta.content === 'string' && rawDelta.content.length > 0) {
        delta.content = rawDelta.content;
      }
      const reasoning = typeof rawDelta.reasoning_content === 'string'
        ? rawDelta.reasoning_content
        : (typeof rawDelta.reasoning === 'string' ? rawDelta.reasoning : '');
      if (reasoning.length > 0) {
        delta.reasoning_content = reasoning;
      }
      if (Array.isArray(rawDelta.tool_calls) && rawDelta.tool_calls.length > 0) {
        delta.tool_calls = rawDelta.tool_calls.map((tc, idx) => {
          const item = { index: Number.isInteger(tc.index) ? tc.index : idx };
          if (tc.id) item.id = tc.id;
          if (tc.type) item.type = tc.type;
          if (tc.function && typeof tc.function === 'object') {
            item.function = {};
            if (typeof tc.function.name === 'string' && tc.function.name.length > 0) {
              item.function.name = tc.function.name;
            }
            if (typeof tc.function.arguments === 'string') {
              item.function.arguments = tc.function.arguments;
            }
          }
          return item;
        });
      }
      if (typeof rawDelta.refusal === 'string' && rawDelta.refusal.length > 0) {
        delta.refusal = rawDelta.refusal;
      }

      const fr = typeof ch.finish_reason === 'string' && ch.finish_reason.length > 0
        ? ch.finish_reason
        : null;

      // Skip completely empty no-op delta frames that carry neither content, role, tool_calls, nor finish_reason
      if (Object.keys(delta).length === 0 && fr === null) {
        continue;
      }
      out.choices.push({
        index: Number.isInteger(ch.index) ? ch.index : 0,
        delta,
        finish_reason: fr,
      });
    }
  }

  if (chunk.usage && typeof chunk.usage === 'object') {
    out.usage = chunk.usage;
  }

  if (out.choices.length === 0 && !out.usage) {
    return null;
  }
  return out;
}

/**
 * Incremental SSE parser + sanitizer.
 */
export function createSseNormalizer(fallbackModel) {
  let buffer = '';
  let sawDone = false;

  function parseBlock(block) {
    const lines = block.split(/\r?\n/);
    const dataParts = [];
    for (const line of lines) {
      if (line.startsWith('data:')) {
        dataParts.push(line.slice(5).replace(/^ /, ''));
      }
    }
    if (dataParts.length === 0) return [];
    const data = dataParts.join('\n').trim();
    if (!data) return [];
    if (data === '[DONE]') {
      sawDone = true;
      return [{ done: true }];
    }
    try {
      const parsed = JSON.parse(data);
      const clean = sanitizeChunk(parsed, fallbackModel);
      return clean ? [{ done: false, chunk: clean }] : [];
    } catch {
      return [];
    }
  }

  return {
    push(text) {
      buffer += text;
      const out = [];
      let m;
      while ((m = /\r?\n\r?\n/.exec(buffer)) !== null) {
        const block = buffer.slice(0, m.index);
        buffer = buffer.slice(m.index + m[0].length);
        out.push(...parseBlock(block));
      }
      return out;
    },
    end() {
      const rest = buffer;
      buffer = '';
      const out = rest.trim() ? parseBlock(rest) : [];
      return { events: out, sawDone };
    },
  };
}

/**
 * Fold sanitized SSE chunks into a single OpenAI chat.completion object.
 */
export function createCompletionAggregator(fallbackModel) {
  let id = 'chatcmpl-wb';
  let created = Math.floor(Date.now() / 1000);
  let model = fallbackModel || 'workbuddy-cli';
  let content = '';
  let reasoningContent = '';
  let finishReason = null;
  let usage = null;
  const toolCallsByIdx = new Map();

  return {
    apply(chunk) {
      if (!chunk || typeof chunk !== 'object') return;
      if (chunk.id) id = chunk.id;
      if (Number.isInteger(chunk.created)) created = chunk.created;
      if (chunk.model) model = chunk.model;
      if (chunk.usage && typeof chunk.usage === 'object') usage = chunk.usage;

      for (const ch of chunk.choices || []) {
        if (ch.index !== undefined && ch.index !== 0) continue;
        const d = ch.delta || {};
        if (typeof d.content === 'string') content += d.content;
        if (typeof d.reasoning_content === 'string') reasoningContent += d.reasoning_content;
        if (Array.isArray(d.tool_calls)) {
          for (const tc of d.tool_calls) {
            const idx = Number.isInteger(tc.index) ? tc.index : toolCallsByIdx.size;
            let slot = toolCallsByIdx.get(idx);
            if (!slot) {
              slot = { id: '', type: 'function', function: { name: '', arguments: '' } };
              toolCallsByIdx.set(idx, slot);
            }
            if (tc.id) slot.id = tc.id;
            if (tc.type) slot.type = tc.type;
            if (tc.function?.name) slot.function.name += tc.function.name;
            if (typeof tc.function?.arguments === 'string') slot.function.arguments += tc.function.arguments;
          }
        }
        if (typeof ch.finish_reason === 'string' && ch.finish_reason) {
          finishReason = ch.finish_reason;
        }
      }
    },
    build() {
      const toolCalls = [...toolCallsByIdx.entries()]
        .sort((a, b) => a[0] - b[0])
        .map(([, v], i) => ({
          id: v.id || `call_wb_${i}`,
          type: v.type || 'function',
          function: {
            name: v.function.name,
            arguments: v.function.arguments,
          },
        }));

      const message = {
        role: 'assistant',
        content: content.length > 0 ? content : (toolCalls.length > 0 ? null : ''),
      };
      if (reasoningContent.length > 0) {
        message.reasoning_content = reasoningContent;
      }
      if (toolCalls.length > 0) {
        message.tool_calls = toolCalls;
      }
      const resolvedFinish = finishReason || (toolCalls.length > 0 ? 'tool_calls' : 'stop');
      return {
        id,
        object: 'chat.completion',
        created,
        model,
        choices: [
          {
            index: 0,
            message,
            logprobs: null,
            finish_reason: resolvedFinish,
          },
        ],
        ...(usage ? { usage } : {}),
      };
    },
  };
}
