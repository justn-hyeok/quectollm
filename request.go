package main

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"net"
)

type parsedRequest struct {
	fields        payload
	model         string
	before, after []byte
}

// Split around the top-level model value, keeping the original payload for retries.
func parseRequest(body []byte) (parsedRequest, bool) {
	d := jsontext.NewDecoder(bytes.NewBuffer(body))
	var p parsedRequest
	if token, err := d.ReadToken(); err != nil || token.Kind() != '{' {
		return p, false
	}
	p.fields = make(payload)
	for d.PeekKind() != '}' {
		name, err := d.ReadToken()
		if err != nil {
			return p, false
		}
		key := name.String()
		value, err := d.ReadValue()
		if err != nil {
			return p, false
		}
		end := int(d.InputOffset())
		start := end - len(value)
		switch key {
		case "model":
			if json.Unmarshal(value, &p.model) != nil || p.model == "" {
				return p, false
			}
			p.before, p.after = body[:start], body[end:]
		case "stream", "tools", "functions", "response_format", "messages", "input", "models", "plugins", "preset", "max_tokens", "max_output_tokens", "max_completion_tokens", "n":
			p.fields[key] = body[start:end]
		}
	}
	if _, err := d.ReadToken(); err != nil || p.model == "" {
		return p, false
	}
	_, err := d.ReadToken()
	return p, err == io.EOF
}

func (p parsedRequest) withModel(model string) (io.Reader, int64) {
	encoded, _ := json.Marshal(model)
	return &net.Buffers{p.before, encoded, p.after}, int64(len(p.before) + len(encoded) + len(p.after))
}

// Session affinity only needs the first user turn, not the rest of the history.
func openingContent(raw []byte) []byte {
	if len(raw) == 0 || raw[0] != '[' {
		return raw
	}
	d := jsontext.NewDecoder(bytes.NewBuffer(raw))
	if _, err := d.ReadToken(); err != nil {
		return raw
	}
	for d.PeekKind() == '{' {
		if _, err := d.ReadToken(); err != nil {
			return raw
		}
		var user bool
		var content []byte
		for d.PeekKind() != '}' {
			name, err := d.ReadToken()
			if err != nil {
				return raw
			}
			key := name.String()
			val, err := d.ReadValue()
			if err != nil {
				return raw
			}
			switch key {
			case "role":
				var role string
				if json.Unmarshal(val, &role) != nil {
					return raw
				}
				user = role == "user"
			case "content":
				end := int(d.InputOffset())
				content = raw[end-len(val) : end]
			}
		}
		if _, err := d.ReadToken(); err != nil {
			return raw
		}
		if user {
			return content
		}
	}
	return raw
}
