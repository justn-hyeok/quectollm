# QuectoLLM

개인 코딩 도구용 로컬 라우터다. Go 1.27과 표준 라이브러리로 빌드한다. macOS 메뉴바를 쓸 때만 cgo와 Cocoa가 필요하다.

## 키 없이 시험하기

    go build -o quectollm .
    ./quectollm -demo

[대시보드](http://127.0.0.1:8787/)의 **자동 전환 시험**을 누른다. 매번 새로 시작하는 모의 요청에서 OpenRouter가 429, OpenCode Go가 503을 반환하면 Synthetic Go가 응답한다. **요청 로그**에서 시도 순서를, **사용량**에서 입력 1,280개, 출력 216개, 캐시 읽기 768개를 확인한다. 데모는 공급자 키를 읽거나 외부로 요청하지 않는다. 잔여량은 예시이며 응답 시간은 로컬 처리 시간이다. 데모에서는 클라이언트의 추론 요청을 받지 않는다.

## macOS 메뉴바 앱 빌드

맥 로그인 세션에서 `security find-identity -v -p codesigning`으로 개인 Apple 개발 인증서를 확인한다. 인증서의 SHA-1 식별자를 `git config --local quecto.signingIdentity`의 값으로 지정하거나 환경 변수 `QUECTO_SIGN_IDENTITY`에 지정한다. 이후 `./build-macos.sh`로 빌드한다. 서명 검증을 통과해야 기존 실행 파일을 교체한다.

같은 인증서와 앱 식별자를 유지하면 키체인이 재빌드한 앱을 인식할 수 있다. 일반 `go build`로 덮어쓰면 임시 서명으로 바뀐다. 이전 서명으로 저장한 키는 대시보드의 **저장된 키 연결**을 눌러 공급자별로 승인한다. macOS에서 **허용**은 이번 접근에만 적용되고 **항상 허용**은 해당 앱의 이후 접근에도 적용된다. 거부한 키는 저장된 채 비활성으로 남는다.

## macOS에서 AI로 설정

맥에 로그인한 사용자 세션에서 `./quectollm -tray`로 시작한 뒤 같은 맥의 대시보드를 연다. SSH 셸에서 직접 실행하면 키체인 접근이 거부될 수 있다. 데모와 외부 API 포트에는 설정 기능이 없다.

1. **AI로 설정**에서 연결할 공급자를 고르고 프롬프트를 만든다. 이 창을 열어둔 채 같은 맥에서 실행되는 신뢰하는 로컬 에이전트에 붙여넣는다.
2. 에이전트는 로컬 `/setup/agent.md`를 읽고 `quectollm setup http://127.0.0.1:8787`을 실행한다. 주소는 실제 관리 포트를 사용한다. 일회용 코드는 표준 입력으로만 전달한다.
3. 에이전트가 알려준 확인 번호와 창의 번호를 대조하고 승인한다. 번호가 다르거나 낯선 요청이면 중단한다.
4. 공식 사이트에서 직접 로그인하고 키를 복사한다. 대시보드에서 해당 공급자의 **가져오기**를 누르고 macOS 확인 창에서 공급자를 다시 확인한다. 이때 클립보드의 값이 선택한 공급자에게 전송되므로 다른 비밀이 들어 있으면 취소한다.
5. OpenRouter는 키 정보, 나머지는 한도 조회로 인증을 확인한다. 성공해야 macOS 키체인에 추가하고 모델 목록을 갱신한다. 검증 중 클립보드가 변경되지 않았으면 내용을 지운다. 실패하면 키가 남을 수 있어 직접 지운다.

코드는 5분 동안 한 번만 사용하며 5회 오류 시 무효가 된다. 승인 후 도우미는 선택한 미완료 공급자와 공식 링크만 조회한다. 15분 경과, 중단, 마지막 키 저장 시 세션이 종료된다. 이미 저장한 키는 유지한다. 다시 시작하면 등록된 공급자는 건너뛴다.

키체인 서비스 이름은 `QuectoLLM.providers`이며 환경 변수가 우선한다. 저장된 키는 로컬 메뉴바 모드에서만 읽는다. 키 교체는 앱을 종료하고 키체인 접근에서 해당 계정 항목을 제거한 뒤 다시 설정한다. 공급자 사이트의 키 폐기는 별도다.

설정 코드는 로컬 프로세스 자체의 권한을 제한하지 않는다. 에이전트에 클립보드 읽기나 브라우저 전체 제어를 허용하지 말고 클립보드 기록과 동기화에 유의한다. 공유 기기에서는 관리 암호를 설정한다. 원격 에이전트를 위해 관리 포트를 공개하지 않는다.

## 환경 변수로 연결

비밀 관리 도구로 현재 셸에 아래 표의 공급자 키를 하나 이상 주입한다. Command Code는 CMD_API_KEY도 읽는다. 키 값을 명령 인자나 파일에 적지 않는다.

    go build -o quectollm .
    ./quectollm

대시보드는 http://127.0.0.1:8787/ 에서 열린다. macOS에서는 ./quectollm -tray 로 시작할 수 있다. 공급자 키가 없어도 가상 키와 연결 설정을 관리할 수 있다. 키를 바꾸면 재시작한다.

클라이언트의 OpenAI Base URL은 http://127.0.0.1:8787/v1 이다. Anthropic Base URL은 /v1을 뺀다. GET /v1/models에서 모델 이름을 확인한다. POST /v1/chat/completions, /v1/responses, /v1/messages가 스트리밍을 지원한다.

| model | 동작 |
|---|---|
| free | 무료로 분류한 모델만 시도 |
| auto | 무료, 저가, 일반 순으로 시도. 유료 사용 가능 |
| quality | 일반, 저가 순으로 시도 |
| 공급자/모델 | 예를 들어 go/glm-5.4 하나로 고정 |

한 요청이 여러 업체로 전송될 수 있다. 민감한 작업은 허용된 모델을 지정한다. 대화마다 고유한 X-Session-Id를 보내면 Command Code와 OpenCode Go의 세션 헤더에 전달한다. 생략하면 첫 사용자 메시지에서 세션을 추정하므로 같은 질문으로 시작한 두 대화가 합쳐질 수 있다.

## 한도와 비용 관리

`./quectollm -free-only`로 실행하면 공급자의 무료 분류 모델만 등록한다. 모델 ID를 직접 지정해도 유료 모델은 호출할 수 없다. 이 모드는 구독 한도를 조회하지 않는다. 공급자 요금 변경이나 부가 서비스 과금까지 차단하려면 각 계정의 추가 사용 및 자동 충전 설정도 확인한다.

일반 실행에서는 키가 있는 구독의 잔여량을 시작 시점과 이후 약 1분마다 조회한다. 대시보드에 공급자가 보낸 갱신 시각을 현지 시각으로 표시한다.

| 공급자 | 확인하는 한도 | 조회 경로 |
|---|---|---|
| [OpenCode Go](https://opencode.ai/docs/go/#usage) | 5시간, 주간, 월간 | `/inference/go/v1/usage` |
| Command Code GOAT | 5시간, 주간 | `/alpha/billing/credits` (변경될 수 있는 내부 형식) |
| [Synthetic Go](https://dev.synthetic.new/docs/synthetic/quotas) | 구독 한도 | `/v2/quotas` |

같은 유료 등급에서는 확인한 한도 중 가장 적게 남은 비율을 기준으로 여유가 큰 공급자를 먼저 시도한다. 한도 하나라도 소진되면 해당 공급자의 유료 경로를 목록에서 제외한다. 다음 조회가 실패하거나 값이 없으면 잔여량 미확인으로 분류하며, 확인된 후보 뒤에 시도할 수 있다. OpenRouter의 유료 모델은 별도로 지정해야 한다. 조회 간격과 동시 요청 때문에 초과 과금을 완전히 막을 수는 없다.

## 연결 방식

| 서비스 | 설정 | 범위 |
|---|---|---|
| [Command Code GOAT](https://commandcode.ai/docs/provider) | COMMAND_CODE_API_KEY | Provider API의 supported_endpoints 적용 |
| [OpenCode Go](https://opencode.ai/docs/go/) | OPENCODE_GO_API_KEY | 공개 목록의 모델별 api에 등록된 chat/completions, messages, responses만 사용한다. 지원 경로가 없는 모델은 제외한다. Console의 Use balance가 켜져 있으면 초과 과금 가능 |
| [OpenRouter](https://openrouter.ai/models) | OPENROUTER_API_KEY | Chat Completions와 스트리밍. 기본값은 무료 모델만 사용 |
| [Synthetic Go](https://synthetic.new/pricing) | SYNTHETIC_API_KEY | Chat Completions, Anthropic Messages. 추가 사용량 과금 설정 확인 |

### Synthetic Go

[Synthetic](https://dev.synthetic.new/docs/api/overview)은 키를 설정하면 공개 텍스트 모델을 불러온다. `infinite:` 별칭은 제외한다. 예를 들어 `synthetic/syn:small:text`로 요청한다. 구독 한도를 넘기기 전에 계정의 추가 사용 설정을 확인한다. Synthetic Go는 `free`에서 제외한다.

### OpenRouter

`OPENROUTER_API_KEY`를 설정하고 재시작한다. 대시보드에서 OpenRouter가 활성화됐는지 확인한다. `/v1/chat/completions`에 `"model":"openrouter/free"`를 보내면 OpenRouter가 무료 모델을 선택한다. 특정 모델은 `/v1/models`에 표시된 `openrouter/공급사/모델:free` 형식으로 지정한다.

공개 목록에서 `:free` 또는 `openrouter/free`이면서 표시 가격이 모두 0인 텍스트 모델만 무료로 분류한다. 유료 모델을 추가하려면 `QUECTO_OPENROUTER_MODELS`에 OpenRouter 원본 모델 ID를 쉼표로 구분해 넣는다. 이때 `auto`와 `quality`에서 비용이 발생할 수 있다. 다른 모델이나 유료 기능을 호출할 수 있는 `models`, `plugins`, `preset` 필드가 있으면 OpenRouter를 건너뛴다. 무료 분류는 결제 한도를 보장하지 않는다.

## 구조와 한계

단일 Go 실행 파일 안에서 서버별로 모델 목록과 요청 기록을 관리한다. 데모는 메모리에서 응답을 생성하고 일반 서버와 같은 라우팅 정책을 사용한다.

- providers.go에 공급자별 API 주소, 키 변수, 세션 헤더, 모델 호환 규칙을 둔다. quota.go는 잔여량 응답을 읽는다.
- routing.go에서 무료 전용 설정과 소진된 한도를 반영한다. 요청마다 호환 모델을 골라 등급 안에서 공급자별 첫 후보를 먼저 시도한다.
- engine.go는 요청을 전달하고 재시도를 관리한다. 응답을 전달하기 시작하면 usage.go에서 토큰 수를 읽고 스트림은 그대로 보낸다.


- catalog.go는 모델과 한도를 모아 한 번에 교체한다. 활성화한 공급자의 공개 목록을 1분마다 갱신한다. 조회가 실패하면 Command Code와 Go만 이전 유료 목록을 유지한다. Claude, Gemini, GPT 계열은 자동 풀에서 제외한다. 학습용으로 표시된 모델과 Contributor 모델은 QUECTO_ALLOW_TRAINING=1에서만 포함한다. 다른 모델도 제공자의 데이터 정책을 확인한다.
- engine.go가 호환 경로를 골라 최대 8회 시도한다. 400은 이번 요청만 건너뛴다. 401, 402, 403은 공급자를 5분, 429는 해당 모델을 Retry-After 또는 1분, 일시적인 서버 오류는 해당 모델을 15초 쉰다. 응답을 전달하기 시작하면 재시도하지 않는다. 연결 실패 전 공급자가 처리한 요청은 중복 과금될 수 있다.
- main.go가 로컬 API, 대시보드, SSE를 제공한다. 최근 100회 시도의 모델명, 상태, 첫 응답 바이트와 완료까지 걸린 시간, 응답에 포함된 토큰 수만 메모리에 보관한다. 프롬프트와 답변은 기록하지 않는다. 입력에는 캐시가 포함된다. JSON 본문이나 SSE 한 줄이 256 KiB를 넘으면 해당 부분의 집계를 건너뛴다. 스트리밍에서 사용량이 필요하면 지원 모델에 `stream_options.include_usage`를 요청한다. free는 모델 분류이며 요금 변경을 막는 결제 한도가 아니다.

## 기기별 가상 키

일반 모드 또는 `-free-only`로 실행하고 로컬 대시보드의 **가상 키**에서 **새 키 만들기**를 누른다. 외부 API는 **연결 설정**에서 따로 관리한다. 데모에서는 키를 만들 수 없다. 기본 관리 주소는 `http://127.0.0.1:8787`이다.

1. 사용처와 분당 요청 수, 총 요청 수를 입력한다. 분당 기본값은 60회이고 총 요청 수 0은 무제한이다.
2. 공급자와 허용 모델을 고른다. 모델은 `go/glm-5.4`처럼 공급자까지 입력한다. 빈 항목은 전체 허용이며, 두 제한을 함께 설정하면 둘 다 만족해야 한다. 자동 전환에도 같은 제한이 적용된다.
3. 키를 발급해 즉시 비밀 관리 도구에 보관한다. 원문은 한 번만 표시한다. 기기에서는 이 키를 Bearer 또는 X-Api-Key로 사용한다. 실제 공급자 키는 서버에만 둔다.
4. 요청 수를 확인하고 필요하면 일시정지, 재개 또는 삭제한다. 변경은 다음 요청부터 적용된다. 모델 목록 조회는 무료다. 인증을 통과한 추론 POST는 결과와 무관하게 1회로 세며, 내부 재시도는 추가로 세지 않는다. 분당 카운터는 매분과 재시작 시 초기화된다.

서버는 OS 설정 폴더 아래 `QuectoLLM/keys.json`에 키 해시, 권한, 누적 횟수를 저장한다. macOS에서는 `~/Library/Application Support/QuectoLLM`, Linux에서는 `$XDG_CONFIG_HOME/QuectoLLM` 또는 `~/.config/QuectoLLM`이다. 같은 저장소는 한 프로세스에서만 사용한다. 분실한 키는 삭제하고 다시 발급한다.

## 외부 기기 연결

기본값은 **이 기기에서만**이다. 재시작하면 외부 API는 다시 꺼진다. 자체 중계 서버가 필요 없다. **관리 포트 8787을 터널에 연결하지 않는다.** 외부 전용 포트는 기본 8788이며 `-api-port`로 바꾼다. 가상 키로 모델 목록과 추론 API만 쓸 수 있다. 관리 화면, 기록, 설정, 데모, 관리용 토큰은 외부 API에서 사용할 수 없다.

- **Tailscale**은 대시보드에서 HTTPS 터널을 적용한 뒤 표시된 `tailscale serve --bg http://127.0.0.1:8788` 명령을 서버에서 실행한다. 앱만 있으면 화면에 실제 CLI 경로가 나온다. `tailscale serve status`로 HTTPS 주소를 확인하고 본인 기기만 접근하도록 Tailscale 정책을 설정한다. 기존 Serve 설정과 충돌하지 않는지 먼저 확인한다.
- **Cloudflare Tunnel**은 직접 관리하는 터널의 공개 호스트에 HTTP 서비스 `http://127.0.0.1:8788`을 지정한다. 스트리밍에는 이름 있는 터널을 쓴다. Quick Tunnel은 SSE를 지원하지 않는다. 터널 운영자는 요청 내용을 처리할 수 있다.
- **기타 HTTPS 터널**도 같은 루프백 주소를 원본으로 지정한다. 외부 주소 입력란은 접속 URL 안내용이며 DNS와 터널을 생성하거나 연결 여부를 검사하지 않는다. OpenAI 클라이언트에는 HTTPS 주소 뒤에 `/v1`을 붙이고 Anthropic은 호스트까지만 입력한다.
- **LAN**은 시작 시 `-lan-ip`에 이 기기의 사설 IP, `-tls-cert`와 `-tls-key`에 신뢰할 수 있는 인증서와 개인 키 파일 경로를 지정한다. 대시보드에서 로컬 네트워크를 적용한다. 인증서에 포함된 IP 또는 도메인을 사용한다.

**이 기기에서만**으로 돌아가면 전용 포트와 진행 중인 연결을 닫는다. Tailscale이나 Cloudflare에서 별도로 설정한 터널은 해당 도구에서 해제한다. 자동으로 터널을 실행하거나 로그인하지 않는다.

## 서버와 검증

기본 주소는 같은 기기의 모든 프로세스가 사용할 수 있다. 공유 기기에서는 QUECTO_TOKEN을 설정한다. API는 Bearer 또는 X-Api-Key, 브라우저는 사용자명 local과 같은 토큰을 비밀번호로 쓴다. 기존 Docker용 루프백 이외의 `-listen`은 QUECTO_TOKEN이 필수인 API 전용 모드다. 이 경우 대시보드와 가상 키 관리는 제공하지 않는다. 이 HTTP 포트는 호스트의 루프백에만 게시하고 외부 연결에는 위의 전용 포트를 쓴다.

    ssh -N -L 8787:127.0.0.1:8787 user@host
    docker build -t quectollm .
    docker run --rm -p 127.0.0.1:8787:8787 -e QUECTO_TOKEN -e COMMAND_CODE_API_KEY -e OPENCODE_GO_API_KEY quectollm
    go test -race ./...
    QUECTO_TEST_PUBLIC=1 go test -count=1 -run TestLiveCatalog -v

컨테이너는 헤드리스 라우터만 제공한다. 마지막 검사는 키 없이 공개 모델 목록 네 개만 조회한다.
