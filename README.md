# QuectoLLM

개인 코딩 도구용 로컬 라우터다. Go 1.27과 표준 라이브러리로 빌드한다. macOS 메뉴바를 쓸 때만 cgo와 Cocoa가 필요하다.

## 시작

비밀 관리 도구로 현재 셸에 COMMAND_CODE_API_KEY, OPENCODE_GO_API_KEY, OPENROUTER_API_KEY 중 하나를 주입한다. Command Code는 CMD_API_KEY도 읽는다. 키 값을 명령 인자나 파일에 적지 않는다.

    go build -o quectollm .
    ./quectollm

대시보드는 http://127.0.0.1:8787/ 에서 열린다. macOS에서는 ./quectollm -tray 로 시작할 수 있다. 키가 없으면 상태 화면만 확인할 수 있다. 키를 바꾸면 재시작한다.

클라이언트의 OpenAI Base URL은 http://127.0.0.1:8787/v1 이다. Anthropic Base URL은 /v1을 뺀다. GET /v1/models에서 모델 이름을 확인한다. POST /v1/chat/completions, /v1/responses, /v1/messages가 스트리밍을 지원한다.

| model | 동작 |
|---|---|
| free | 무료로 분류한 모델만 시도 |
| auto | 무료, 저가, 일반 순으로 시도. 유료 사용 가능 |
| quality | 일반, 저가 순으로 시도 |
| 공급자/모델 | 예를 들어 go/glm-5.4 하나로 고정 |

한 요청이 여러 업체로 전송될 수 있다. 민감한 작업은 허용된 모델을 지정한다. 대화마다 고유한 X-Session-Id를 보내면 Command Code에도 전달한다. 생략하면 첫 사용자 메시지에서 세션을 추정하므로 같은 질문으로 시작한 두 대화가 합쳐질 수 있다.

## 연결 방식

| 서비스 | 설정 | 범위 |
|---|---|---|
| [Command Code GOAT](https://commandcode.ai/docs/provider) | COMMAND_CODE_API_KEY | Provider API의 supported_endpoints 적용 |
| [OpenCode Go](https://opencode.ai/docs/go/) | OPENCODE_GO_API_KEY | 공개 목록의 모델별 api에 등록된 chat/completions, messages, responses만 사용한다. 지원 경로가 없는 모델은 제외한다. Console의 Use balance가 켜져 있으면 초과 과금 가능 |
| [OpenRouter](https://openrouter.ai/models) | OPENROUTER_API_KEY | Chat Completions와 스트리밍. 기본값은 무료 모델만 사용 |
| [Z.AI 일반 API](https://docs.z.ai/guides/overview/pricing) | ZAI_API_KEY | GLM-4.7-Flash, GLM-4.5-Flash |
| Alibaba 일반 API | DASHSCOPE_API_KEY 및 QUECTO_ALLOW_PAYG=1 | 싱가포르 일반 API의 qwen-plus, qwen-max. 구독과 별도 과금 |

### OpenRouter

`OPENROUTER_API_KEY`를 설정하고 재시작한다. 대시보드에서 OpenRouter가 활성화됐는지 확인한다. `/v1/chat/completions`에 `"model":"openrouter/free"`를 보내면 OpenRouter가 무료 모델을 선택한다. 특정 모델은 `/v1/models`에 표시된 `openrouter/공급사/모델:free` 형식으로 지정한다.

공개 목록에서 `:free` 또는 `openrouter/free`이면서 표시 가격이 모두 0인 텍스트 모델만 무료로 분류한다. 유료 모델을 추가하려면 `QUECTO_OPENROUTER_MODELS`에 OpenRouter 원본 모델 ID를 쉼표로 구분해 넣는다. 이때 `auto`와 `quality`에서 비용이 발생할 수 있다. 다른 모델이나 유료 기능을 호출할 수 있는 `models`, `plugins`, `preset` 필드가 있으면 OpenRouter를 건너뛴다. 무료 분류는 결제 한도를 보장하지 않는다.

### 구독 도구 직접 실행

[Z.AI Coding Plan](https://docs.z.ai/devpack/faq), [Alibaba Coding Plan](https://www.alibabacloud.com/help/en/model-studio/coding-plan), [Token Plan](https://www.alibabacloud.com/help/en/model-studio/token-plan-overview)은 기본적으로 꺼져 있다. 다음 명령은 실제 터미널에서 설치된 [Claude Code](https://www.alibabacloud.com/help/en/model-studio/claude-code)를 실행한다. direct 모드에서는 해당 도구에 구독 키를 전달한다. [Z.AI 설정](https://docs.z.ai/devpack/tool/claude)도 참고한다. 도구의 기존 설정이 충돌하면 사용 전 /status에서 대상 서비스와 모델을 확인한다.

| 실행 | 전용 환경 변수 |
|---|---|
| ./quectollm direct zai | ZAI_CODING_KEY |
| ./quectollm direct coding | ALIBABA_CODING_KEY |
| ./quectollm direct token | ALIBABA_TOKEN_PLAN_KEY |
| ./quectollm direct chatgpt | 기존 Codex CLI 실행. 로그인과 모델 설정은 Codex가 관리 |

## 비공식 구독 풀

전용 키와 아래 모델 목록을 모두 설정한 플랜만 라우터에 추가한다. 각 값은 쉼표로 구분한 모델 ID다. 키만 설정하면 direct 모드만 사용한다. 목록을 지우고 재시작하면 자동 풀에서 빠진다.

| 플랜 | 모델 목록 예시 | 지원 경로 |
|---|---|---|
| Z.AI Coding | QUECTO_ZAI_CODING_MODELS=glm-5.3-flash | chat/completions, messages |
| Alibaba Coding | QUECTO_ALIBABA_CODING_MODELS=qwen3.7-plus | chat/completions, messages |
| Alibaba Token | QUECTO_ALIBABA_TOKEN_MODELS=auto | chat/completions, messages, responses |

위 예시는 모델 접근을 보장하지 않는다. 실제 플랜에서 지원하는 ID를 선택한다. [Z.AI](https://docs.z.ai/devpack/tool/others)와 [Alibaba](https://www.alibabacloud.com/help/en/model-studio/codex)의 플랜 전용 주소로 보낸다. 제3자 프록시나 자동화 호출은 약관 위반으로 구독이 정지되거나 키가 차단될 수 있다.

구독 모델은 일반 등급이며 free에서 제외한다. auto는 무료 후보를 먼저 시도한다. 이후 auto와 quality는 호환되는 구독이 있으면 유료 후보 중 공급자별 첫 모델을 먼저 시도한 뒤 나머지를 시도한다. 특정 플랜으로 고정하려면 plan-zai/glm-5.3-flash, plan-coding/qwen3.7-plus, plan-token/auto처럼 지정한다. 다른 공급자로 폴백하면 그 공급자의 키와 요금 정책이 적용된다.

## 구조와 한계

- catalog.go가 공급자별 키와 허용 모델을 관리한다. Command Code, Go, OpenRouter의 공개 목록을 1분마다 갱신한다. 조회가 실패하면 Command Code와 Go만 이전 유료 목록을 유지한다. Claude, Gemini, GPT 계열은 자동 풀에서 제외한다. 학습용으로 표시된 모델과 Contributor 모델은 QUECTO_ALLOW_TRAINING=1에서만 포함한다. 다른 모델도 제공자의 데이터 정책을 확인한다.
- engine.go가 호환 경로를 골라 최대 8회 시도한다. 400은 이번 요청만 건너뛴다. 401과 403은 공급자를 5분, 429는 해당 모델을 Retry-After 또는 1분, 일시적인 서버 오류는 해당 모델을 15초 쉰다. 응답을 전달하기 시작하면 재시도하지 않는다. 연결 실패 전 공급자가 처리한 요청은 중복 과금될 수 있다.
- main.go가 로컬 API, 대시보드, SSE를 제공한다. 최근 100건의 모델명, 상태, 시간만 메모리에 보관한다. 사용량은 응답 오류로 판단한다. 실제 잔액과 한도는 각 콘솔에서 확인한다. free는 모델 분류이며 요금 변경을 막는 결제 한도가 아니다.
- direct.go는 구독용 도구 실행을 HTTP 처리와 분리한다. 구독 전용 키를 일반 API 변수에 넣지 않는다.

## 서버와 검증

기본 주소는 같은 기기의 모든 프로세스가 사용할 수 있다. 공유 기기에서는 QUECTO_TOKEN을 설정한다. API는 Bearer 또는 X-Api-Key, 브라우저는 사용자명 local과 같은 토큰을 비밀번호로 쓴다. 외부 바인딩에는 토큰이 필수다. HTTP를 인터넷에 노출하지 않는다.

    ssh -N -L 8787:127.0.0.1:8787 user@host
    docker build -t quectollm .
    docker run --rm -p 127.0.0.1:8787:8787 -e QUECTO_TOKEN -e COMMAND_CODE_API_KEY -e OPENCODE_GO_API_KEY quectollm
    go test -race ./...
    QUECTO_TEST_PUBLIC=1 go test -count=1 -run TestLiveCatalog -v

컨테이너는 헤드리스 라우터만 제공한다. 마지막 검사는 키 없이 공개 모델 목록 세 개만 조회한다.
