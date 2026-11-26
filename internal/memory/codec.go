package memory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// DecodedPayload retains the original top-level JSON envelope alongside the
// normalized message list so unmodified messages and unmodeled fields round-trip
// losslessly across both OpenAI Chat Completions and Anthropic Messages formats.
type DecodedPayload struct {
	Format       WireFormat
	Envelope     map[string]json.RawMessage
	SystemIsList bool
	HasTopSystem bool
	Messages     []NormalizedMessage
}

// DecodeBody parses an OpenAI Chat Completions or Anthropic Messages JSON body
// into a lossless DecodedPayload.
func DecodeBody(body []byte, format WireFormat) (*DecodedPayload, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("memory codec decode envelope: %w", err)
	}
	if envelope == nil {
		return nil, fmt.Errorf("memory codec: empty JSON object")
	}

	if format == "" {
		format = detectWireFormat(envelope)
	}

	decoded := &DecodedPayload{
		Format:   format,
		Envelope: envelope,
	}

	var msgs []NormalizedMessage
	if format == WireFormatAnthropic {
		if rawSys, ok := envelope["system"]; ok && !isJSONNull(rawSys) {
			sysMsg, isList, err := decodeAnthropicSystem(rawSys)
			if err != nil {
				return nil, fmt.Errorf("memory codec decode anthropic system: %w", err)
			}
			decoded.HasTopSystem = true
			decoded.SystemIsList = isList
			msgs = append(msgs, sysMsg)
		}
	}

	if rawMsgs, ok := envelope["messages"]; ok && !isJSONNull(rawMsgs) {
		var rawList []json.RawMessage
		if err := json.Unmarshal(rawMsgs, &rawList); err != nil {
			return nil, fmt.Errorf("memory codec decode messages array: %w", err)
		}
		if cap(msgs) < len(msgs)+len(rawList) {
			next := make([]NormalizedMessage, len(msgs), len(msgs)+len(rawList))
			copy(next, msgs)
			msgs = next
		}
		for _, rawMsg := range rawList {
			var m NormalizedMessage
			var err error
			if format == WireFormatAnthropic {
				m, err = decodeAnthropicMessage(rawMsg)
			} else {
				m, err = decodeOpenAIMessage(rawMsg)
			}
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, m)
		}
	}

	decoded.Messages = msgs
	return decoded, nil
}

// EncodeBody serializes msgs back into the original payload envelope, emitting
// untouched messages and content parts verbatim from their Raw JSON so upstream
// prompt prefix caches and unmodeled provider fields remain intact.
func EncodeBody(decoded *DecodedPayload, msgs []NormalizedMessage) ([]byte, error) {
	if decoded == nil || decoded.Envelope == nil {
		return nil, fmt.Errorf("memory codec: nil decoded payload")
	}

	outEnv := make(map[string]json.RawMessage, len(decoded.Envelope)+1)
	for k, v := range decoded.Envelope {
		outEnv[k] = cloneBytes(v)
	}

	if decoded.Format == WireFormatAnthropic {
		var sysMsgs []NormalizedMessage
		bodyStart := 0
		for bodyStart < len(msgs) && (msgs[bodyStart].IsSystemTop || isSystemLikeRole(msgs[bodyStart].Role)) {
			sysMsgs = append(sysMsgs, msgs[bodyStart])
			bodyStart++
		}

		if len(sysMsgs) > 0 {
			rawSys, err := encodeAnthropicSystem(sysMsgs, decoded.SystemIsList)
			if err != nil {
				return nil, fmt.Errorf("memory codec encode anthropic system: %w", err)
			}
			outEnv["system"] = rawSys
		}

		bodyMsgs := msgs[bodyStart:]
		encodedMsgs := make([]json.RawMessage, 0, len(bodyMsgs))
		for i := range bodyMsgs {
			raw, err := encodeAnthropicMessage(&bodyMsgs[i])
			if err != nil {
				return nil, err
			}
			encodedMsgs = append(encodedMsgs, raw)
		}
		rawMsgs, err := json.Marshal(encodedMsgs)
		if err != nil {
			return nil, fmt.Errorf("memory codec marshal anthropic messages: %w", err)
		}
		outEnv["messages"] = rawMsgs
	} else {
		encodedMsgs := make([]json.RawMessage, 0, len(msgs))
		for i := range msgs {
			raw, err := encodeOpenAIMessage(&msgs[i])
			if err != nil {
				return nil, err
			}
			encodedMsgs = append(encodedMsgs, raw)
		}
		rawMsgs, err := json.Marshal(encodedMsgs)
		if err != nil {
			return nil, fmt.Errorf("memory codec marshal openai messages: %w", err)
		}
		outEnv["messages"] = rawMsgs
	}

	return json.Marshal(outEnv)
}

func detectWireFormat(env map[string]json.RawMessage) WireFormat {
	if rawSys, ok := env["system"]; ok && !isJSONNull(rawSys) {
		return WireFormatAnthropic
	}
	if rawMsgs, ok := env["messages"]; ok && (bytes.Contains(rawMsgs, []byte(`"tool_use"`)) || bytes.Contains(rawMsgs, []byte(`"tool_result"`))) {
		return WireFormatAnthropic
	}
	return WireFormatOpenAI
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func decodeAnthropicSystem(raw json.RawMessage) (NormalizedMessage, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return NormalizedMessage{}, false, err
		}
		return NormalizedMessage{
			Role:        RoleSystem,
			Content:     text,
			IsSystemTop: true,
			Raw:         cloneBytes(raw),
		}, false, nil
	}

	var rawParts []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawParts); err != nil {
		return NormalizedMessage{}, false, err
	}
	parts, err := decodeContentParts(rawParts, true)
	if err != nil {
		return NormalizedMessage{}, false, err
	}
	return NormalizedMessage{
		Role:        RoleSystem,
		Content:     flattenPartsText(parts),
		Parts:       parts,
		HasParts:    true,
		IsSystemTop: true,
		Raw:         cloneBytes(raw),
	}, true, nil
}

func encodeAnthropicSystem(sysMsgs []NormalizedMessage, preferList bool) (json.RawMessage, error) {
	if len(sysMsgs) == 1 {
		m := &sysMsgs[0]
		if !m.Modified && len(m.Raw) > 0 {
			return cloneBytes(m.Raw), nil
		}
		if m.HasParts && len(m.Parts) > 0 {
			return encodeContentParts(m.Parts, true)
		}
		if preferList {
			return json.Marshal([]map[string]any{{"type": "text", "text": m.Content}})
		}
		return json.Marshal(m.Content)
	}

	// Multiple system messages (rare): merge into blocks if list-mode or string join.
	if preferList {
		parts := make([]ContentPart, 0, len(sysMsgs))
		for i := range sysMsgs {
			if sysMsgs[i].HasParts && len(sysMsgs[i].Parts) > 0 {
				parts = append(parts, sysMsgs[i].Parts...)
			} else if sysMsgs[i].Content != "" {
				parts = append(parts, ContentPart{Type: "text", Text: sysMsgs[i].Content, Modified: true})
			}
		}
		return encodeContentParts(parts, true)
	}

	var b strings.Builder
	for i := range sysMsgs {
		txt := sysMsgs[i].Content
		if txt == "" && len(sysMsgs[i].Parts) > 0 {
			txt = flattenPartsText(sysMsgs[i].Parts)
		}
		if txt == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(txt)
	}
	return json.Marshal(b.String())
}

func decodeOpenAIMessage(raw json.RawMessage) (NormalizedMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return NormalizedMessage{}, fmt.Errorf("memory codec decode openai message: %w", err)
	}
	m := NormalizedMessage{
		Raw: cloneBytes(raw),
	}

	if v, ok := fields["role"]; ok {
		var role string
		_ = json.Unmarshal(v, &role)
		m.Role = MessageRole(strings.ToLower(strings.TrimSpace(role)))
	}
	if v, ok := fields["name"]; ok {
		_ = json.Unmarshal(v, &m.Name)
	}
	if v, ok := fields["tool_call_id"]; ok {
		_ = json.Unmarshal(v, &m.ToolCallID)
	}
	if v, ok := fields["content"]; ok && !isJSONNull(v) {
		trimmed := bytes.TrimSpace(v)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var rawParts []json.RawMessage
			if err := json.Unmarshal(trimmed, &rawParts); err == nil {
				parts, perr := decodeContentParts(rawParts, false)
				if perr != nil {
					return NormalizedMessage{}, perr
				}
				m.HasParts = true
				m.Parts = parts
				m.Content = flattenPartsText(parts)
			}
		} else {
			var text string
			if err := json.Unmarshal(trimmed, &text); err == nil {
				m.Content = text
			}
		}
	}
	if v, ok := fields["tool_calls"]; ok && !isJSONNull(v) {
		var rawCalls []json.RawMessage
		if err := json.Unmarshal(v, &rawCalls); err == nil {
			calls := make([]ToolCallRef, 0, len(rawCalls))
			for _, rc := range rawCalls {
				var tc struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				}
				if err := json.Unmarshal(rc, &tc); err == nil {
					ref := enrichToolCallRef(ToolCallRef{
						ID:        tc.ID,
						Type:      tc.Type,
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
						Raw:       cloneBytes(rc),
					})
					calls = append(calls, ref)
				}
			}
			m.ToolCalls = calls
		}
	}

	for k, v := range fields {
		switch k {
		case "role", "content", "name", "tool_call_id", "tool_calls":
			continue
		default:
			if m.Extra == nil {
				m.Extra = make(map[string]json.RawMessage)
			}
			m.Extra[k] = cloneBytes(v)
		}
	}
	return m, nil
}

func encodeOpenAIMessage(m *NormalizedMessage) (json.RawMessage, error) {
	if !m.Modified && len(m.Raw) > 0 {
		return cloneBytes(m.Raw), nil
	}

	obj := make(map[string]json.RawMessage, len(m.Extra)+5)
	for k, v := range m.Extra {
		obj[k] = cloneBytes(v)
	}
	roleBytes, err := json.Marshal(string(m.Role))
	if err != nil {
		return nil, err
	}
	obj["role"] = roleBytes

	if m.HasParts && len(m.Parts) > 0 {
		rawParts, err := encodeContentParts(m.Parts, false)
		if err != nil {
			return nil, err
		}
		obj["content"] = rawParts
	} else {
		contentBytes, err := json.Marshal(m.Content)
		if err != nil {
			return nil, err
		}
		obj["content"] = contentBytes
	}

	if m.Name != "" {
		b, err := json.Marshal(m.Name)
		if err != nil {
			return nil, err
		}
		obj["name"] = b
	}
	if m.ToolCallID != "" {
		b, err := json.Marshal(m.ToolCallID)
		if err != nil {
			return nil, err
		}
		obj["tool_call_id"] = b
	}
	if len(m.ToolCalls) > 0 {
		rawCalls := make([]json.RawMessage, 0, len(m.ToolCalls))
		for i := range m.ToolCalls {
			tc := &m.ToolCalls[i]
			if len(tc.Raw) > 0 {
				rawCalls = append(rawCalls, cloneBytes(tc.Raw))
				continue
			}
			callType := tc.Type
			if callType == "" {
				callType = "function"
			}
			b, err := json.Marshal(map[string]any{
				"id":   tc.ID,
				"type": callType,
				"function": map[string]any{
					"name":      tc.Name,
					"arguments": tc.Arguments,
				},
			})
			if err != nil {
				return nil, err
			}
			rawCalls = append(rawCalls, b)
		}
		b, err := json.Marshal(rawCalls)
		if err != nil {
			return nil, err
		}
		obj["tool_calls"] = b
	}

	return json.Marshal(obj)
}

func decodeAnthropicMessage(raw json.RawMessage) (NormalizedMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return NormalizedMessage{}, fmt.Errorf("memory codec decode anthropic message: %w", err)
	}
	m := NormalizedMessage{
		Raw: cloneBytes(raw),
	}
	if v, ok := fields["role"]; ok {
		var role string
		_ = json.Unmarshal(v, &role)
		m.Role = MessageRole(strings.ToLower(strings.TrimSpace(role)))
	}
	if v, ok := fields["content"]; ok && !isJSONNull(v) {
		trimmed := bytes.TrimSpace(v)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var rawParts []json.RawMessage
			if err := json.Unmarshal(trimmed, &rawParts); err == nil {
				parts, perr := decodeContentParts(rawParts, true)
				if perr != nil {
					return NormalizedMessage{}, perr
				}
				m.HasParts = true
				m.Parts = parts
				m.Content = flattenPartsText(parts)

				var toolResultIDs []string
				for i := range parts {
					p := &parts[i]
					switch p.Type {
					case "tool_use":
						ref := enrichToolCallRef(ToolCallRef{
							ID:        p.ID,
							Type:      "tool_use",
							Name:      p.Name,
							Arguments: string(p.Input),
							Raw:       cloneBytes(p.Raw),
						})
						m.ToolCalls = append(m.ToolCalls, ref)
					case "tool_result":
						if p.ToolUseID != "" {
							toolResultIDs = append(toolResultIDs, p.ToolUseID)
						}
					}
				}
				if len(toolResultIDs) == 1 {
					m.ToolCallID = toolResultIDs[0]
				}
			}
		} else {
			var text string
			if err := json.Unmarshal(trimmed, &text); err == nil {
				m.Content = text
			}
		}
	}

	for k, v := range fields {
		if k == "role" || k == "content" {
			continue
		}
		if m.Extra == nil {
			m.Extra = make(map[string]json.RawMessage)
		}
		m.Extra[k] = cloneBytes(v)
	}
	return m, nil
}

func encodeAnthropicMessage(m *NormalizedMessage) (json.RawMessage, error) {
	if !m.Modified && len(m.Raw) > 0 {
		return cloneBytes(m.Raw), nil
	}

	obj := make(map[string]json.RawMessage, len(m.Extra)+2)
	for k, v := range m.Extra {
		obj[k] = cloneBytes(v)
	}
	roleBytes, err := json.Marshal(string(m.Role))
	if err != nil {
		return nil, err
	}
	obj["role"] = roleBytes

	if m.HasParts && len(m.Parts) > 0 {
		rawParts, err := encodeContentParts(m.Parts, true)
		if err != nil {
			return nil, err
		}
		obj["content"] = rawParts
	} else {
		contentBytes, err := json.Marshal(m.Content)
		if err != nil {
			return nil, err
		}
		obj["content"] = contentBytes
	}

	return json.Marshal(obj)
}

func decodeContentParts(rawParts []json.RawMessage, anthropic bool) ([]ContentPart, error) {
	parts := make([]ContentPart, 0, len(rawParts))
	for _, rp := range rawParts {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rp, &fields); err != nil {
			return nil, fmt.Errorf("memory codec decode content part: %w", err)
		}
		p := ContentPart{
			Raw: cloneBytes(rp),
		}
		if v, ok := fields["type"]; ok {
			_ = json.Unmarshal(v, &p.Type)
		}
		if v, ok := fields["text"]; ok {
			_ = json.Unmarshal(v, &p.Text)
		}
		if anthropic {
			if v, ok := fields["id"]; ok {
				_ = json.Unmarshal(v, &p.ID)
			}
			if v, ok := fields["name"]; ok {
				_ = json.Unmarshal(v, &p.Name)
			}
			if v, ok := fields["input"]; ok {
				p.Input = cloneBytes(v)
			}
			if v, ok := fields["tool_use_id"]; ok {
				_ = json.Unmarshal(v, &p.ToolUseID)
			}
			if v, ok := fields["content"]; ok {
				p.Content = cloneBytes(v)
			}
			if v, ok := fields["is_error"]; ok {
				_ = json.Unmarshal(v, &p.IsError)
			}
		}
		for k, v := range fields {
			switch k {
			case "type", "text":
				continue
			case "id", "name", "input", "tool_use_id", "content", "is_error":
				if anthropic {
					continue
				}
			}
			if p.Extra == nil {
				p.Extra = make(map[string]json.RawMessage)
			}
			p.Extra[k] = cloneBytes(v)
		}
		parts = append(parts, p)
	}
	return parts, nil
}

func encodeContentParts(parts []ContentPart, anthropic bool) (json.RawMessage, error) {
	rawParts := make([]json.RawMessage, 0, len(parts))
	for i := range parts {
		p := &parts[i]
		if !p.Modified && len(p.Raw) > 0 {
			rawParts = append(rawParts, cloneBytes(p.Raw))
			continue
		}
		obj := make(map[string]json.RawMessage, len(p.Extra)+6)
		for k, v := range p.Extra {
			obj[k] = cloneBytes(v)
		}
		partType := p.Type
		if partType == "" {
			partType = "text"
		}
		tb, err := json.Marshal(partType)
		if err != nil {
			return nil, err
		}
		obj["type"] = tb

		if partType == "text" || p.Text != "" {
			b, err := json.Marshal(p.Text)
			if err != nil {
				return nil, err
			}
			obj["text"] = b
		}
		if anthropic {
			if p.ID != "" {
				b, err := json.Marshal(p.ID)
				if err != nil {
					return nil, err
				}
				obj["id"] = b
			}
			if p.Name != "" {
				b, err := json.Marshal(p.Name)
				if err != nil {
					return nil, err
				}
				obj["name"] = b
			}
			if len(p.Input) > 0 {
				obj["input"] = cloneBytes(p.Input)
			}
			if p.ToolUseID != "" {
				b, err := json.Marshal(p.ToolUseID)
				if err != nil {
					return nil, err
				}
				obj["tool_use_id"] = b
			}
			if len(p.Content) > 0 {
				obj["content"] = cloneBytes(p.Content)
			}
			if p.IsError {
				obj["is_error"] = json.RawMessage("true")
			}
		}

		encoded, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		rawParts = append(rawParts, encoded)
	}
	return json.Marshal(rawParts)
}

// ExtractAssistantResponseText extracts plain assistant response text from either
// a non-streaming JSON payload (OpenAI or Anthropic) or an SSE stream buffer.
func ExtractAssistantResponseText(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}

	// Non-streaming JSON response (OpenAI Chat Completions or Anthropic Messages).
	if trimmed[0] == '{' {
		if text := extractNonStreamAssistantText(trimmed); text != "" {
			return text
		}
	}

	// SSE stream buffer ("data: {...}\n\n").
	var out strings.Builder
	for _, line := range bytes.Split(trimmed, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || payload[0] != '{' {
			continue
		}
		if delta := extractStreamChunkText(payload); delta != "" {
			out.WriteString(delta)
		}
	}
	return strings.TrimSpace(out.String())
}

func extractNonStreamAssistantText(payload []byte) string {
	var resp struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return ""
	}
	if len(resp.Choices) > 0 && len(resp.Choices[0].Message.Content) > 0 {
		txt, _ := extractToolResultContent(resp.Choices[0].Message.Content)
		if trimmed := strings.TrimSpace(txt); trimmed != "" {
			return trimmed
		}
	}
	if len(resp.Content) > 0 {
		var b strings.Builder
		for _, blk := range resp.Content {
			if blk.Type == "text" && blk.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(blk.Text)
			}
		}
		if trimmed := strings.TrimSpace(b.String()); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func extractStreamChunkText(payload []byte) string {
	var chunk struct {
		Type    string `json:"type"`
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
		Delta struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return ""
	}
	if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
		return chunk.Choices[0].Delta.Content
	}
	if chunk.Type == "content_block_delta" && chunk.Delta.Text != "" {
		return chunk.Delta.Text
	}
	return ""
}
