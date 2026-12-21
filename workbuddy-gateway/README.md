<div align="center">

# ⚡ workbuddy-cli-gateway

**공식 WorkBuddy / CodeBuddy CLI 인프로세스 커널 기반 초저지연 HTTP/2 OpenAI 호환 게이트웨이**

[![CI](https://github.com/yazzang-homelab/workbuddy-cli-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/yazzang-homelab/workbuddy-cli-gateway/actions/workflows/ci.yml)
[![Node.js](https://img.shields.io/badge/Node.js-%3E%3D22-339933?logo=node.js&logoColor=white)](https://nodejs.org/)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Gateway Round-Trip](https://img.shields.io/badge/Gateway%20%2B%20CLI%20Round--Trip-p50%2051.8ms%20%7C%20p95%2062.9ms-brightgreen)](#-실측-벤치마크)
[![L1 Cache](https://img.shields.io/badge/L1%20Cache%20Hit-0.26ms%20internal%20%7C%203.45ms%20HTTP-00b894)](#-실측-벤치마크)
[![Protocol](https://img.shields.io/badge/API-OpenAI%20%2Fv1%20%C2%B7%20HTTP%2F2-6c5ce7)](#-http-api-및-텔레메트리-헤더)

**한국어** · [English](README.en.md)

</div>

---

`workbuddy-cli-gateway`는 Tencent 공식 **`@tencent-ai/codebuddy-code/server`** 인프로세스 커널을 데몬 기동 시 단 한 번만 부팅해, **GJC (`gjc /model`), OpenCodex (`ocx`), OpenAI SDK, `curl`**에서 WorkBuddy / CodeBuddy 모델을 **무상태(stateless) OpenAI `/v1/chat/completions` API**로 바로 쓸 수 있게 해주는 100% 클린룸 MIT 게이트웨이입니다.

매 요청마다 CLI 프로세스를 새로 띄우거나(`3.5~5.0s`), `--serve` 잡을 폴링(`2.5~8.0s`)하는 기존 방식의 병목을 완전히 제거해 **게이트웨이 + 공식 CLI 커널 전체 한바퀴 오버헤드를 p50 `51.81ms` / p95 `62.86ms` (< 100ms)** 까지 끌어내렸습니다.

> [!NOTE]
> 기존 OAuth 2.0 + MCP(`/mcp`) 기반 v1 게이트웨이([`yazzang-homelab/wb-openai-gateway`](https://github.com/yazzang-homelab/wb-openai-gateway))의 차세대 클린룸 후속작입니다. 원본 코드 의존성이 전혀 없는 MIT 라이선스 프로젝트이며, Tencent · WorkBuddy · CodeBuddy와는 무관한 비공식 오픈소스입니다.

---

## 🧭 아키텍처 (5-Layer Ultra-Low-Latency Pipeline)

```mermaid
flowchart LR
    C["GJC / OpenCodex / OpenAI SDK"] -->|"POST /v1/chat/completions (Bearer)"| S["Gateway HTTP Server (127.0.0.1:18796, TCP_NODELAY)"]
    S --> L1["L1 RAM LRU Cache + Singleflight"]
    L1 -->|"Cache HIT (< 3.5ms)"| C
    L1 -->|"Cache MISS"| P["Pre-Warmed Resident Session Pool (4 slots, max 16)"]
    P --> K["Official @tencent-ai/codebuddy-code/server Kernel (In-Process)"]
    K -->|"X-Conversation-ID Intercept + Official CLI Headers"| H2["Persistent Multiplexed HTTP/2 Pool (25s PING + H1 Fallback)"]
    H2 -->|"POST /v2/chat/completions"| UP["WorkBuddy Upstream (www.codebuddy.ai)"]
    UP -->|"Zero-Copy Normalized SSE Stream"| C
    K -.->|"Deferred Async Settle + /v1/traces 200 Sink"| TS["Local Loopback terminalServer (0ms on Critical Path)"]
```

### 왜 이 방식이 가장 진보된 구조인가요?

| 레이어 | 핵심 기법 | 해결한 병목 |
|---|---|---|
| **1. 인프로세스 공식 CLI 커널** | `@tencent-ai/codebuddy-code/server` (`InMemorySessionStore`, `settingSources: []`)를 데몬 시작 시 **1회만 부팅** | 매 요청 `codebuddy -p` 스폰 및 16MB 번들·DI 부팅(**3,500~5,000ms 제거**), 디스크 I/O 제거 |
| **2. 프리워밍 세션 풀 + 비동기 정산** | 4개 상주 슬롯을 기동 시 로컬 `terminalServer`로 프리워밍(원격 호출 0회) + `X-Conversation-ID` 헤더 기반 결정적 상관관계 매핑 + 응답 플러시 후 `setImmediate` 지연 정산 | 세션 콜드 초기화 제거, `cliPostMs = 0ms`, `/v1/traces` 블로킹(**150~250ms 제거**), 동시 요청 레이스 방지 |
| **3. 영속 멀티플렉싱 HTTP/2 풀** | `node:http2` 단일 영속 세션 + 25초 `PING` keep-alive + `goaway`/오류 시 자동 재연결 & HTTP/1.1 Keep-Alive 폴백 + 클라이언트 중단 시 `NGHTTP2_CANCEL` 전파 | 매 요청 TCP/TLS 핸드셰이크(**150~250ms 제거**), 병렬 서브에이전트 버스트 시 소켓 고갈 방지 |
| **4. 완전한 OpenAI/GJC 프로토콜 호환** | 공식 CLI 인증 헤더를 유지한 채 호출자의 멀티턴 `messages`(`developer`→`system`, `messages[0].role === "system"` 강제), 네이티브 `tools`/`tool_choice`, `reasoning_effort`, 이미지 파트를 병합하고 Tencent SSE 특이값(`finish_reason: ""`, `tool_calls: []`) 실시간 정규화 | `11128` 채널 검증 오류 원천 차단, 프롬프트 주입 없는 **네이티브 `tool_calls`·`reasoning_content`·실제 `usage`** 전달 |
| **5. L1 RAM 캐시 + Singleflight** | 정규화 SHA-256 키 기반 바운드 LRU 캐시(512개, 5분 TTL, `temperature <= 0.2`, 비밀값 패턴 저장 거부) + 동시 중복 요청 단일화 | 반복/결정적 요청 **서버 내부 `0.26ms` / HTTP `3.45ms`**, 버스트 중복 쿼터 절감 |

---

## 📊 실측 벤치마크

모든 수치는 **1-OCPU ARM64 호스트 (Node.js v24.20.0, `@tencent-ai/codebuddy-code@2.191.3`)** 기준 실측값입니다.

| 방식 / 경로 | 측정 대상 | p50 | p95 | max | 비고 |
|---|---|---:|---:|---:|---|
| 기존 `codebuddy -p` 매 요청 스폰 | CLI 콜드 오버헤드 | ~4,200 ms | ~5,000 ms | — | 매 턴 Node + 16MB 번들 재기동 |
| 기존 `wb-agent-gateway` (`--serve` 폴링) | 게이트웨이 + 폴링 오버헤드 | ~3,500 ms | ~8,000 ms | — | 700~1,200ms 폴링 + 잡 생성 |
| **`workbuddy-cli-gateway` (미캐시 풀커널)** | HTTP + 인증 + 공식 CLI 커널 + 정규화 (`--mode=kernel-mock`, 10회) | **51.81 ms** | **62.86 ms** | **82.81 ms** | **전 회차 < 100ms 통과** (`cliPreMs` p50 `45.42ms`) |
| **`workbuddy-cli-gateway` (L1 캐시 HIT)** | 게이트웨이 HTTP 전체 한바퀴 (5회) | **3.45 ms** | **5.09 ms** | — | 서버 내부 `0.26ms` |
| **`OpenCodex (ocx)` 경유 L1 캐시 E2E** | `client → ocx → gateway → ocx → client` (5회) | **42.22 ms** | **47.59 ms** | **84.42 ms** | 첫 TCP 연결 포함 전 회차 **< 100ms** |
| **라이브 WorkBuddy H2 미캐시 호출** | `deepseek-v4.1-flash` (`gatewayOverheadMs` vs 원격 LLM) | **85.27 ms** *(오버헤드)* | — | — | 원격 Tencent LLM 추론 `~1.0~1.5s` 별도 |

> [!TIP]
> 원격 Tencent 서버의 실제 LLM 추론(한국↔Tencent Cloud 왕복 + 프리필/디코딩)은 물리적으로 약 1.0~1.5초가 소요됩니다. 이 게이트웨이는 **클라이언트 ↔ 프록시 ↔ 공식 WorkBuddy CLI 커널 왕복 오버헤드를 100ms 이내(p50 ~52ms)**로, **캐시 적중 전체 왕복을 3~48ms**로 압축합니다.

---

## 🤖 지원 모델 카탈로그

기동 시 및 15분마다 `GET https://www.workbuddy.ai/v3/config`를 영속 H2 세션으로 조회해 메타데이터를 자동 갱신하며, 계정 권한으로 거부(`11158`/`11102`)된 모델은 자동으로 숨겨 클라이언트가 죽은 모델을 고르지 않도록 보호합니다.

| 모델 ID | 컨텍스트 | 최대 출력 | 추론 강도 (`reasoning_effort`) | 비전 (이미지) | 비고 |
|---|---:|---:|---|:---:|---|
| `deepseek-v4.1-flash` | 1M | 128K | `low`, `high` *(기본)*, `max` | ✅ | 기본 권장 · 추론+도구 검증 |
| `minimax-m3.1-flash` | 1M | 128K | `low`, `medium`, `high` *(기본)*, `xhigh`, `max` | ✅ | 추론+도구 검증 |
| `glm-5.3-flash` | 1M | 32K | `low`, `high` *(기본)*, `max` | — | 추론+도구 검증 |
| `glm-5.3` | 1M | 48K | `low`, `high` *(기본)*, `max` | — | |
| `glm-5.2` | 1M | 48K | `high` *(기본)*, `xhigh` | — | 추론+도구 검증 |
| `kimi-k3` | 1M | 32K | — | ✅ | |
| `deepseek-v4.1-flash-sg` | 1M | 128K | `low`, `high` *(기본)*, `max` | ✅ | 싱가포르 라우트 |
| `fast-model` | 200K | 32K | — | ✅ | 빠른 별칭 |
| `balanced-model` | 256K | 32K | — | ✅ | 균형 별칭 |
| `default-model` | 176K | 24K | — | ✅ | 자동 선택 |

Pro 계정을 사용 중이라면 `POST /admin/refresh-models`에 `{"admitUnknown": true, "clearDenied": true}`를 보내 계정 권한에 포함된 상위 모델(`gpt-6-astra`, `gpt-6.1-sol`, `grok-4.7`, `gemini-3.8-flash` 등)도 즉시 카탈로그에 편입할 수 있습니다.

---

## 🚀 빠른 시작 (Quick Start)

### 1. 설치 (Node.js >= 22)

```bash
git clone https://github.com/yazzang-homelab/workbuddy-cli-gateway.git
cd workbuddy-cli-gateway

# 공식 WorkBuddy / CodeBuddy CLI 커널 설치 (선택적 네이티브 PTY/샌드박스 바이너리 제외)
npm install --omit=optional @tencent-ai/codebuddy-code@2.191.3
```

### 2. 자격 증명 및 루프백 토큰 준비 (`chmod 600`)

```bash
mkdir -p ~/.workbuddy-cli-gateway
chmod 700 ~/.workbuddy-cli-gateway

# 1) 게이트웨이 자체 Bearer 토큰 (64-hex)
openssl rand -hex 32 > ~/.workbuddy-cli-gateway/provider.token
chmod 600 ~/.workbuddy-cli-gateway/provider.token

# 2) WorkBuddy / CodeBuddy API 키
cat > ~/.workbuddy-cli-gateway/upstream.env <<'EOF'
CODEBUDDY_API_KEY=<YOUR_CODEBUDDY_API_KEY>
EOF
chmod 600 ~/.workbuddy-cli-gateway/upstream.env
```

### 3. 실행 및 헬스 체크

```bash
set -a && source ~/.workbuddy-cli-gateway/upstream.env && set +a
GATEWAY_HOST=127.0.0.1 \
GATEWAY_PORT=18796 \
GATEWAY_TOKEN_FILE=~/.workbuddy-cli-gateway/provider.token \
GATEWAY_POOL_SIZE=4 \
node src/main.mjs
```

다른 터미널에서 확인:

```bash
# 루프백 헬스 & 레이턴시 통계
curl -sS http://127.0.0.1:18796/health | jq .

# 모델 목록
curl -sS -H "Authorization: Bearer $(cat ~/.workbuddy-cli-gateway/provider.token)" \
  http://127.0.0.1:18796/v1/models | jq '.data[].id'

# 채팅 완료 (스트리밍 + 추론 + 도구 호출 지원)
curl -sS -H "Authorization: Bearer $(cat ~/.workbuddy-cli-gateway/provider.token)" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek-v4.1-flash",
    "messages": [{"role": "user", "content": "Reply with OK"}],
    "reasoning_effort": "low",
    "stream": false
  }' \
  http://127.0.0.1:18796/v1/chat/completions | jq .
```

### 4. systemd 유저 서비스 상시 구동

```bash
mkdir -p ~/.config/systemd/user
cp deploy/workbuddy-cli-gateway.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now workbuddy-cli-gateway.service
systemctl --user status workbuddy-cli-gateway.service
```

---

## 🔗 OpenCodex (`ocx`) & GJC (`/model`) 연동

1. **OpenCodex (`ocx`) 등록**: [`examples/opencodex-provider.json`](examples/opencodex-provider.json)의 `providers["workbuddy-cli"]` 블록을 `~/.opencodex/config.json`에 추가하고 `apiKey`에 `~/.workbuddy-cli-gateway/provider.token` 값을 넣은 뒤 `opencodex-proxy.service`를 재시작합니다.
2. **GJC (`/model`) 연결**: [`examples/gjc-models.yml`](examples/gjc-models.yml)처럼 OpenCodex 허브(`discovery: openai-models-list`) 또는 게이트웨이 직접 연결을 설정합니다.
3. **실사용 테스트**:
   ```bash
   gjc --list-models | grep workbuddy-cli
   gjc --model=oci-ocx/workbuddy-cli/deepseek-v4.1-flash --thinking=low -p "Reply with OK"
   ```

---

## 📡 HTTP API 및 텔레메트리 헤더

| 엔드포인트 | 인증 | 설명 |
|---|---|---|
| `GET /health` | 없음 *(루프백 전용)* | 준비 상태, CLI 버전, H2 연결 여부, 세션 풀, L1 캐시 적중률, `p50/p95/p99` 지연 통계 |
| `GET /v1/models` | `Bearer` | 현재 권한이 확인된 활성 모델 목록 (OpenAI 호환 + `context_length`, `max_output_tokens`, `reasoning_efforts`) |
| `GET /v1/models/:id` | `Bearer` | 단일 모델 메타데이터 조회 |
| `POST /v1/chat/completions` | `Bearer` | 스트리밍 SSE / 논스트리밍 JSON, 네이티브 `tools`/`tool_choice`, `reasoning_effort`, 멀티모달 이미지 지원 |
| `POST /admin/refresh-models` | `Bearer` | `/v3/config` 즉시 재조회 (`{"clearDenied": true, "admitUnknown": true}` 선택) |

모든 `/v1/chat/completions` 응답에는 구간별 실측 헤더가 함께 반환됩니다:

- `X-WorkBuddy-CLI-Pre-Ms`: 공식 CLI 커널 진입 → 업스트림 요청 발사까지 소요 시간(ms)
- `X-WorkBuddy-Gateway-Overhead-Ms`: 업스트림 원격 시간을 제외한 순수 게이트웨이 + CLI 오버헤드(ms)
- `X-WorkBuddy-Upstream-Ms`: 업스트림 HTTP 왕복 + 추론 소요 시간(ms)
- `X-WorkBuddy-Transport`: 실제 사용된 전송 계층 (`h2` | `h1` | `l1-ram`)
- `X-WorkBuddy-Cache`: 캐시 상태 (`HIT` | `MISS` | `COALESCED` | `BYPASS`) — 요청에 `Cache-Control: no-cache` 또는 `x-workbuddy-no-cache: 1`을 주면 캐시를 우회합니다.

---

## 🧪 테스트 및 벤치마크

```bash
# 오프라인 단위·통합 테스트 (네트워크 불필요)
npm test

# 실제 공식 CLI 커널 + 0ms 루프백 업스트림 한바퀴 벤치마크 (< 100ms 검증)
node scripts/benchmark.mjs --mode=kernel-mock --rounds=10

# 라이브 OpenCodex 엔드포인트 MISS + L1 HIT 벤치마크
OCX_BASE_URL=http://127.0.0.1:10100/v1 OCX_API_KEY=<TOKEN> \
  node scripts/benchmark.mjs --mode=live-ocx --model=workbuddy-cli/deepseek-v4.1-flash
```

---

## 🔒 보안 설계

- **루프백 기본 바인딩**: 기본 `127.0.0.1:18796`에만 리스닝해 외부 네트워크 노출을 차단합니다.
- **상수 시간 인증**: 모든 `/v1/*`, `/admin/*` 요청은 `crypto.timingSafeEqual`로 Bearer 토큰을 검증합니다.
- **비밀값 격리 및 마스킹**: `CODEBUDDY_API_KEY`와 `provider.token`은 `chmod 600` 파일로만 읽으며, 오류 메시지·로그·L1 캐시에서 비밀값 패턴(`sk-`, `Bearer `, JWT 등)을 자동 마스킹하거나 캐시 저장을 거부합니다.
- **샌드박스 프로세스 격리**: `deploy/workbuddy-cli-gateway.service`에 `NoNewPrivileges=yes`, `MemoryMax=1G`가 적용되어 있으며, 커널은 `tools: []`, `settingSources: []`, `InMemorySessionStore`로 로컬 파일·명령을 절대 실행하지 않습니다.

---

## 📄 라이선스

[MIT License](LICENSE) © 2026 yazzang-homelab
