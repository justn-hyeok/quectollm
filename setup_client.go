package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The device secret stays in this process, never in the agent transcript.
func setupClient(args []string) error {
	usage := errors.New("usage: quectollm setup http://127.0.0.1:8787")
	if len(args) != 1 {
		return usage
	}
	u, err := url.Parse(args[0])
	if err != nil || u.Scheme != "http" || u.User != nil || u.Port() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return usage
	}
	switch u.Hostname() {
	case "127.0.0.1", "::1", "localhost":
	default:
		return usage
	}
	client := http.Client{Transport: &http.Transport{}, Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	fmt.Println("일회용 코드 입력")
	code, _ := bufio.NewReader(io.LimitReader(os.Stdin, 64)).ReadString('\n')
	body, _ := json.Marshal(map[string]string{"code": strings.TrimSpace(code)})
	base := "http://" + u.Host + "/setup/"
	res, err := client.Post(base+"device", "application/json", bytes.NewReader(body))
	if err != nil {
		return errors.New("설정 서버에 연결할 수 없습니다")
	}
	var pairing struct{ Device, Match string }
	err = json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&pairing)
	res.Body.Close()
	if res.StatusCode != 200 || err != nil || pairing.Device == "" {
		return errors.New("만료되었거나 잘못된 코드입니다")
	}
	fmt.Println("대시보드에서 확인 번호를 대조하고 승인하세요:", pairing.Match)
	var last string
	for deadline := time.Now().Add(20 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		req, _ := http.NewRequest("GET", base+"status", nil)
		req.Header.Set("X-Quecto-Device", pairing.Device)
		res, err := client.Do(req)
		if err != nil {
			return errors.New("설정 서버 연결이 끊겼습니다")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 8192))
		res.Body.Close()
		if err != nil {
			return errors.New("설정 응답을 읽을 수 없습니다")
		}
		switch res.StatusCode {
		case 202:
			continue
		case 200:
			if string(data) != last {
				last = string(data)
				fmt.Print(last)
			}
		case 410:
			fmt.Println("세션 종료 · 완료 여부는 대시보드에서 확인하세요")
			return nil
		default:
			return errors.New("설정 요청이 거부되었습니다")
		}
	}
	return errors.New("설정 시간이 만료되었습니다")
}
