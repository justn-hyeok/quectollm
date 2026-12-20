# QuectoLLM

개인 코딩 도구용 로컬 라우터다. Go 1.27과 표준 라이브러리로 빌드한다. macOS 메뉴바를 쓸 때만 cgo와 Cocoa가 필요하다.

## 시작

비밀 관리 도구로 현재 셸에 아래 표의 공급자 키를 하나 이상 주입한다. Command Code는 CMD_API_KEY도 읽는다. 키 값을 명령 인자나 파일에 적지 않는다.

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
| [Synthetic Go](https://synthetic.new/pricing) | SYNTHETIC_API_KEY | Chat Completions, Anthropic Messages. 추가 사용량 과금 설정 확인 |
| [Chutes AI](https://chutes.ai/pricing/) | CHUTES_API_KEY 및 QUECTO_CHUTES_MODELS | Chat Completions. Base 적용 여부는 계정에서 확인 |

### Chutes AI와 Synthetic Go

[Chutes 공개 모델 목록](https://llm.chutes.ai/v1/models)에서 사용할 텍스트 모델의 원본 ID만 골라 `QUECTO_CHUTES_MODELS`에 쉼표로 구분해 넣는다. 예를 들어 `QUECTO_CHUTES_MODELS=Qwen/Qwen3.8-27B-TEE`로 설정하고 재시작하면 `chutes/Qwen/Qwen3.8-27B-TEE`로 요청할 수 있다. 키만 있으면 비활성 상태를 유지한다. 공개 요금표는 선불 종량제를 안내한다. 라우터는 Base 구독 적용 여부를 판별하지 못하며 자동 전환 시에도 잔액이 차감될 수 있다.

[Synthetic](https://dev.synthetic.new/docs/api/overview)은 키를 설정하면 공개 텍스트 모델을 불러온다. `infinite:` 별칭은 제외한다. 예를 들어 `synthetic/syn:small:text`로 요청한다. 구독 한도를 넘기기 전에 계정의 추가 사용 설정을 확인한다. 두 서비스 모두 `free`에서 제외한다.

### OpenRouter

`OPENROUTER_API_KEY`를 설정하고 재시작한다. 대시보드에서 OpenRouter가 활성화됐는지 확인한다. `/v1/chat/completions`에 `"model":"openrouter/free"`를 보내면 OpenRouter가 무료 모델을 선택한다. 특정 모델은 `/v1/models`에 표시된 `openrouter/공급사/모델:free` 형식으로 지정한다.

공개 목록에서 `:free` 또는 `openrouter/free`이면서 표시 가격이 모두 0인 텍스트 모델만 무료로 분류한다. 유료 모델을 추가하려면 `QUECTO_OPENROUTER_MODELS`에 OpenRouter 원본 모델 ID를 쉼표로 구분해 넣는다. 이때 `auto`와 `quality`에서 비용이 발생할 수 있다. 다른 모델이나 유료 기능을 호출할 수 있는 `models`, `plugins`, `preset` 필드가 있으면 OpenRouter를 건너뛴다. 무료 분류는 결제 한도를 보장하지 않는다.

## 구조와 한계

- catalog.go가 공급자별 키와 허용 모델을 관리한다. 활성화한 공급자의 공개 목록을 1분마다 갱신한다. 조회가 실패하면 Command Code와 Go만 이전 유료 목록을 유지한다. Claude, Gemini, GPT 계열은 자동 풀에서 제외한다. 학습용으로 표시된 모델과 Contributor 모델은 QUECTO_ALLOW_TRAINING=1에서만 포함한다. 다른 모델도 제공자의 데이터 정책을 확인한다.
- engine.go가 호환 경로를 골라 최대 8회 시도한다. 400은 이번 요청만 건너뛴다. 401, 402, 403은 공급자를 5분, 429는 해당 모델을 Retry-After 또는 1분, 일시적인 서버 오류는 해당 모델을 15초 쉰다. 응답을 전달하기 시작하면 재시도하지 않는다. 연결 실패 전 공급자가 처리한 요청은 중복 과금될 수 있다.
- main.go가 로컬 API, 대시보드, SSE를 제공한다. 최근 100건의 모델명, 상태, 시간만 메모리에 보관한다. 사용량은 응답 오류로 판단한다. 실제 잔액과 한도는 각 콘솔에서 확인한다. free는 모델 분류이며 요금 변경을 막는 결제 한도가 아니다.

## 서버와 검증

기본 주소는 같은 기기의 모든 프로세스가 사용할 수 있다. 공유 기기에서는 QUECTO_TOKEN을 설정한다. API는 Bearer 또는 X-Api-Key, 브라우저는 사용자명 local과 같은 토큰을 비밀번호로 쓴다. 외부 바인딩에는 토큰이 필수다. HTTP를 인터넷에 노출하지 않는다.

    ssh -N -L 8787:127.0.0.1:8787 user@host
    docker build -t quectollm .
    docker run --rm -p 127.0.0.1:8787:8787 -e QUECTO_TOKEN -e COMMAND_CODE_API_KEY -e OPENCODE_GO_API_KEY quectollm
    go test -race ./...
    QUECTO_TEST_PUBLIC=1 go test -count=1 -run TestLiveCatalog -v

컨테이너는 헤드리스 라우터만 제공한다. 마지막 검사는 키 없이 공개 모델 목록 다섯 개만 조회한다.
