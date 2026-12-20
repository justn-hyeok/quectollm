# QuectoLLM CLI와 MCP

먼저 QuectoLLM을 실행하고 같은 기기에서 CLI를 사용하세요. 관리 주소는 기본적으로 `http://127.0.0.1:8787`입니다. 포트를 바꿨다면 `QUECTO_URL`에 루프백 주소와 포트를 지정하세요. 관리자 인증이 켜져 있으면 실행 환경에서 `QUECTO_TOKEN`을 전달하세요. 명령 인자나 MCP 설정 파일에 인증 값을 적지 마세요.

## 조회

```sh
quectollm status
quectollm models
quectollm quota
quectollm usage -from 2026-12-01T00:00:00+09:00 -to 2026-12-08T00:00:00+09:00
quectollm logs -limit 50
quectollm logs -f
quectollm tunnel status
```

`usage`와 `logs`는 `-key`로 가상 키 공개 ID를 지정할 수 있습니다. ID는 `quectollm keys list`에서 확인하세요. `logs`는 최근 20건이 기본이며 1~500건까지 지정할 수 있습니다. `logs -f`는 새 기록만 한 줄씩 출력합니다. Ctrl+C로 종료하세요.

## 가상 키 관리

```sh
quectollm keys create -owner dev -project demo -rpm 30 demo-cli
quectollm keys list
```

발급은 대화형 터미널에서만 가능합니다. 발급 직후에만 표시되는 키를 안전하게 보관하세요. `keys pause ID`로 중지하고 `keys resume ID`로 재개합니다. `keys revoke ID`는 즉시 폐기하며 되돌릴 수 없습니다. 모든 명령의 옵션은 `quectollm help`에서 확인하세요.

## MCP 연결

MCP 클라이언트에서 stdio 서버를 등록하세요. 실행 파일이 PATH에 없으면 `command`에 절대 경로를 넣으세요.

```json
{
  "mcpServers": {
    "quectollm": {
      "command": "quectollm",
      "args": ["mcp"]
    }
  }
}
```

`status`, `models`, `quota`, `usage`, `logs`를 읽기 전용으로 제공합니다. `usage`와 `logs`는 `from`, `to`에 RFC3339 시각을, `key`에 공개 ID를 받습니다. `logs`에는 `limit`도 지정할 수 있습니다. MCP는 프롬프트, 응답 본문, 인증 키를 제공하지 않습니다. 연결한 클라이언트에는 모델명과 사용량, 공개 ID 등이 전달될 수 있습니다.
