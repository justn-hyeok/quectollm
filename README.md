[![QuectoLLM — One endpoint. Multiple providers.](showcase/banner.svg)](https://justn-hyeok.github.io/quectollm/)

# QuectoLLM

**Watch one request survive two provider failures.** · [Interactive tour](https://justn-hyeok.github.io/quectollm/)

[한국어](README.ko.md)

A local router for personal coding tools. Point your OpenAI- or Anthropic-compatible client at one address, and QuectoLLM picks a provider from the subscriptions you already have. If one is rate-limited, out of quota or down, it tries the next.

It is a single Go binary with a built-in dashboard, usage history and virtual keys for your other devices. The dashboard is in Korean. This page covers the essentials in English, and the [Korean README](README.ko.md) has the full reference.

## Try it without keys

You need Go 1.27.

```sh
go build -o quectollm .
./quectollm -demo
```

Open <http://127.0.0.1:8787/> and select **자동 전환 시험** (Test failover). In this simulated request OpenRouter returns 429, OpenCode Go returns 503 and Synthetic Go answers. The demo reads no keys and sends nothing outside your machine.

## Connect your providers

Run `./quectollm` and open **연결 설정 → 호환 공급자 연결** on the local dashboard. Choose **OpenAI compatible** (Chat Completions) or **Anthropic compatible** (Messages), enter a trusted Base URL and API key, then select **Connect**. A bare host gets `/v1`. Include any other API prefix yourself. Only loopback servers may use HTTP or omit the key. Redirects are blocked.

QuectoLLM uses the host and protocol as the name and requests `GET /models` under that base. If the list is unsupported, enter comma-separated model IDs and reconnect. An empty JSON validation request checks the inference route without a model or prompt. Public lists and validation errors cannot prove inference permission. The first real request may incur charges.

Use **수정** to rediscover models or change settings and **삭제** to disconnect. Changes apply immediately and survive restarts. Re-enter the key when changing the URL or protocol. Connections are encrypted locally with AES-GCM. Protect the entire configuration directory, since both ciphertext and the separate owner-only key file live there. Settings exports omit connections.

Compatible models join standard-tier routing and unrestricted virtual keys immediately. They are excluded from `free` and `-free-only`. Unknown quota blocks routes with a required reserve. Unknown pricing blocks USD-limited keys. **고급 설정** accepts input and output USD per million tokens for all models and a priority from −10 to 10 (higher first within the tier under default routing). Model-specific policy prices override these rates.

For the built-in providers below, load keys into your shell from a secret manager before starting QuectoLLM.

| Provider | Variable | APIs |
| --- | --- | --- |
| [Command Code GOAT](https://commandcode.ai/docs/provider) | `COMMAND_CODE_API_KEY` | The endpoints each model lists |
| [OpenCode Go](https://opencode.ai/docs/go/) | `OPENCODE_GO_API_KEY` | Chat Completions, Messages or Responses, depending on the model |
| [OpenRouter](https://openrouter.ai/models) | `OPENROUTER_API_KEY` | Chat Completions. Free models only by default |
| [Synthetic Go](https://synthetic.new/pricing) | `SYNTHETIC_API_KEY` | Chat Completions, Messages |

On macOS, `./quectollm -tray` runs it from the menu bar and can store keys in Keychain. See [APP.md](APP.md) (Korean).

If the official Devin CLI is installed and signed in on the same machine, you can also turn on its free SWE models in the dashboard's default policy. This is off by default, text-only, and used only when you name a `devin/` model or add one to a group. Devin may keep its own copy of the conversation.

Set your client's base URL:

- OpenAI-compatible: `http://127.0.0.1:8787/v1`
- Anthropic-compatible: `http://127.0.0.1:8787`

Then choose a model. `GET /v1/models` lists the names.

| Model | What it does |
| --- | --- |
| `free` | Tries only models classified as free |
| `auto` | Tries free, then low-cost, then standard models. Can use paid quota |
| `quality` | Tries standard models, then low-cost ones |
| `go/glm-5.4` | Uses exactly that provider and model |
| `group/name` | Uses a group you define in the dashboard |

## How it chooses

Within a price tier, `auto` and `quality` favor the provider with the most quota left. Upcoming resets, recent response time and cache use adjust the order. Providers reporting a full outage move to the back. The request log shows why each attempt was made.

A request gets up to eight attempts. Retired models, rate limits and server errors move it to the next candidate, but a request rejected as invalid (400) is never passed on to a paid model. Compatible providers return generic errors to prevent credential disclosure. Once a response starts reaching your client, it is never retried. A long response keeps running as long as data arrives, and is cut after five minutes of silence.

The dashboard shows interrupted streams by provider. It checks for `[DONE]` (Chat Completions), `message_stop` (Messages), or `response.completed` (Responses). An upstream read error or a missing completion event is logged as 502, even if the HTTP response already started with 200. No bytes are added or replayed. The rate excludes client write failures, older logs, and streams whose completion could not be checked because an SSE line exceeded 256 KiB.

## Before you rely on it

- **Your prompt can reach several providers.** Name a specific model for sensitive work.
- **It cannot guarantee zero charges.** Quota is checked about once a minute, and a failed request may still be billed. Use `-free-only` to block paid models, and turn off overage and automatic top-ups in each provider account.
- **Any process on your machine can use the default address.** Set `QUECTO_TOKEN` on a shared computer.
- **Usage metadata is kept for 30 days** in a local SQLite file. Prompt and response recording is off each time the server starts.

## Other devices

Create a virtual key in the dashboard for each device. You can limit its providers, models, request rate, tokens and spending. Provider keys stay on the server.

External access is off at every start. When you turn it on, it uses a separate port, `8788`, that serves only the model list and inference APIs. Connect it through Tailscale, Cloudflare Tunnel or a LAN certificate. **Never expose the admin port, `8787`.** The [Korean README](README.ko.md#외부-기기-연결) has the steps.

## Command line and MCP

`quectollm status`, `models`, `quota`, `usage` and `logs` read from the running server. `quectollm mcp` offers the same data to MCP clients, read-only and without prompts or keys. Run `quectollm help` for options, or see [CLI.md](CLI.md) (Korean).

## Docker

The container runs only the API and requires `QUECTO_TOKEN`.

```sh
docker build -t quectollm .
docker run --rm -p 127.0.0.1:8787:8787 -e QUECTO_TOKEN -e OPENCODE_GO_API_KEY quectollm
```

## Development

```sh
go vet ./...
go test -race ./...
```

[Performance measurements](PERFORMANCE.md) (Korean) explain how to reproduce the local overhead tests.

## License

[MIT](LICENSE)
