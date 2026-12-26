package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

type jsonLine struct {
	Line      int
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Message   *message        `json:"message"`
	Payload   json.RawMessage `json:"payload"`
	Item      json.RawMessage `json:"item"`
	Raw       json.RawMessage `json:"-"`
}

type message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	ToolName  string          `json:"tool_name"`
}

type pendingTool struct {
	Name string
	Kind Kind
}

const imageAttachment = "[Image attachment]"
const maxJSONLineSize = 32 * 1024 * 1024

func ParseFile(path string) (Transcript, error) {
	path = storedTranscript(NormalizeTranscriptPath(path))
	data, err := readTranscript(path)
	if err != nil {
		return Transcript{}, err
	}
	tr, err := Parse(data)
	if err != nil {
		return Transcript{}, err
	}
	tr.Path = path
	return tr, nil
}

func Parse(data []byte) (Transcript, error) {
	provider, capture := detectFormat(data)
	switch provider {
	case ProviderAntigravity:
		if capture {
			blocks, err := parseAntigravityCapture(data)
			return indexBlocks(provider, blocks, true), err
		}
		blocks, err := parseAntigravity(data)
		return finish(provider, blocks), err
	case ProviderClaude:
		blocks, err := parseClaude(data)
		return finish(provider, blocks), err
	case ProviderCodex:
		blocks, err := parseCodex(data)
		return finish(provider, blocks), err
	default:
		return Transcript{Provider: ProviderUnknown}, fmt.Errorf("unknown transcript format")
	}
}

func finish(provider Provider, blocks []Block) Transcript {
	return indexBlocks(provider, blocks, false)
}

func indexBlocks(provider Provider, blocks []Block, assignedTurns bool) Transcript {
	out := make([]Block, 0, len(blocks))
	turn := 0
	for _, b := range blocks {
		if provider == ProviderCodex && len(out) > 0 && duplicateCodexUserTransport(out[len(out)-1], b) {
			continue
		}
		if strings.TrimSpace(b.Text) == "" && !isToolish(b.Kind) {
			continue
		}
		if b.Kind == KindUser {
			turn++
		}
		b.Provider = provider
		b.Index = len(out)
		if !assignedTurns {
			b.Turn = turn
		}
		out = append(out, b)
	}
	return Transcript{Provider: provider, Blocks: out}
}

func duplicateCodexUserTransport(previous, current Block) bool {
	if previous.Kind != KindUser || current.Kind != KindUser {
		return false
	}
	if compactWhitespace(previous.Text) != compactWhitespace(current.Text) {
		return false
	}
	a, b := rawEntryType(previous.Raw), rawEntryType(current.Raw)
	if (a == "event_msg" && b == "response_item") || (a == "response_item" && b == "event_msg") {
		return true
	}
	return previous.Timestamp != "" && previous.Timestamp == current.Timestamp
}

func compactWhitespace(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
}

func rawEntryType(raw json.RawMessage) string {
	var envelope struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &envelope)
	return envelope.Type
}

func Detect(data []byte) Provider {
	provider, _ := detectFormat(data)
	return provider
}

func detectFormat(data []byte) (provider Provider, capture bool) {
	s := bufio.NewScanner(bytes.NewReader(data))
	s.Buffer(make([]byte, 0, 1024*1024), maxJSONLineSize)
	for s.Scan() {
		if p, c := detectRecordFormat(s.Bytes()); p != ProviderUnknown {
			return p, c
		}
	}
	// Print mode can emit a single pretty-printed JSON object.
	if data = bytes.TrimSpace(data); bytes.HasPrefix(data, []byte("{")) && bytes.ContainsRune(data, '\n') {
		if p, c := detectRecordFormat(data); c {
			return p, c
		}
	}
	return ProviderUnknown, false
}

func detectProviderLine(line []byte) Provider {
	provider, _ := detectRecordFormat(line)
	return provider
}

func detectRecordFormat(line []byte) (Provider, bool) {
	var obj map[string]any
	if json.Unmarshal(line, &obj) != nil {
		return ProviderUnknown, false
	}
	if isAntigravityRecord(obj) {
		return ProviderAntigravity, false
	}
	if isAntigravityCapture(obj) {
		return ProviderAntigravity, true
	}
	switch obj["type"] {
	case "session_meta", "thread.started":
		return ProviderCodex, false
	case "item.completed":
		if _, ok := obj["item"]; ok {
			return ProviderCodex, false
		}
	case "user", "assistant":
		return ProviderClaude, false
	}
	return ProviderUnknown, false
}

func parseClaude(data []byte) ([]Block, error) {
	var blocks []Block
	pending := map[string]pendingTool{}
	seenToolIDs := map[string]bool{}

	err := scanJSONLines(data, func(entry jsonLine) {
		if entry.Type != "user" && entry.Type != "assistant" {
			return
		}
		if entry.Message == nil {
			return
		}
		entry.Raw = bytes.Clone(entry.Raw)
		role := entry.Message.Role
		if role == "" {
			role = entry.Type
		}
		switch role {
		case "user":
			c := entry.Message.Content
			if isJSONString(c) {
				text := strings.TrimSpace(readJSONString(c))
				if text != "" {
					blocks = append(blocks, Block{Kind: KindUser, Role: "user", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
				}
				return
			}
			arr := decodeContentArray(c)
			var textParts []string
			for _, cb := range arr {
				switch cb.Type {
				case "tool_result":
					text := toolResultText(cb.Content)
					pt := pending[cb.ToolUseID]
					kind := KindToolResult
					if pt.Kind == KindCommand {
						kind = KindCommandResult
					}
					blocks = append(blocks, Block{Kind: kind, Role: "tool", Text: strings.TrimSpace(text), ToolID: cb.ToolUseID, ToolName: pt.Name, Timestamp: entry.Timestamp, IsError: cb.IsError, Raw: entry.Raw})
				case "text":
					if strings.TrimSpace(cb.Text) != "" {
						textParts = append(textParts, cb.Text)
					}
				case "image":
					textParts = append(textParts, imageAttachment)
				}
			}
			if len(textParts) > 0 {
				text := strings.TrimSpace(strings.Join(textParts, "\n"))
				if text != "" {
					blocks = append(blocks, Block{Kind: KindUser, Role: "user", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
				}
			}
		case "assistant":
			arr := decodeContentArray(entry.Message.Content)
			for _, cb := range arr {
				switch cb.Type {
				case "text":
					text := strings.TrimSpace(cb.Text)
					if text != "" && text != "No response requested." {
						blocks = append(blocks, Block{Kind: KindAssistant, Role: "assistant", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
					}
				case "image":
					blocks = append(blocks, Block{Kind: KindAssistant, Role: "assistant", Text: imageAttachment, Timestamp: entry.Timestamp, Raw: entry.Raw})
				case "thinking":
					text := strings.TrimSpace(cb.Thinking)
					if text != "" {
						blocks = append(blocks, Block{Kind: KindThinking, Role: "assistant", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
					}
				case "tool_use":
					if cb.ID != "" && seenToolIDs[cb.ID] {
						continue
					}
					seenToolIDs[cb.ID] = true
					kind := toolCallKind(cb.Name)
					input := cb.Input
					if input == nil {
						input = map[string]any{}
					}
					blocks = append(blocks, Block{Kind: kind, Role: "assistant", ToolID: cb.ID, ToolName: cb.Name, ToolInput: input, Timestamp: entry.Timestamp, Raw: entry.Raw})
					pending[cb.ID] = pendingTool{Name: cb.Name, Kind: kind}
				}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return blocks, nil
}

func parseCodex(data []byte) ([]Block, error) {
	entries, err := readJSONLines(data)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.Type == "thread.started" || (entry.Type == "item.completed" && len(entry.Item) > 0) {
			return parseCodexNew(entries), nil
		}
	}
	return parseCodexLegacy(entries), nil
}

func parseCodexNew(entries []jsonLine) []Block {
	var blocks []Block
	pending := map[string]pendingTool{}
	for _, entry := range entries {
		if entry.Type != "item.completed" || len(entry.Item) == 0 {
			continue
		}
		var item map[string]any
		if json.Unmarshal(entry.Item, &item) != nil {
			continue
		}
		itemType := stringValue(item["type"])
		switch itemType {
		case "message":
			role := stringValue(item["role"])
			text := textFromCodexContent(item["content"], role == "user")
			if text == "" {
				continue
			}
			if role == "user" {
				blocks = append(blocks, Block{Kind: KindUser, Role: "user", Text: extractCodexUserText(text), Timestamp: entry.Timestamp, Raw: entry.Raw})
			} else if role == "assistant" {
				blocks = append(blocks, Block{Kind: KindAssistant, Role: "assistant", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
			}
		case "agent_message":
			text := strings.TrimSpace(stringValue(item["text"]))
			if text != "" {
				blocks = append(blocks, Block{Kind: KindAssistant, Role: "assistant", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
			}
		case "reasoning":
			text := reasoningText(item)
			if text != "" {
				blocks = append(blocks, Block{Kind: KindThinking, Role: "assistant", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
			}
		case "command_execution":
			id := stringValue(item["id"])
			cmd := cleanShellCommand(stringValue(item["command"]))
			blocks = append(blocks, Block{Kind: KindCommand, Role: "assistant", ToolID: id, ToolName: "Bash", ToolInput: map[string]any{"command": cmd}, Timestamp: entry.Timestamp, Raw: entry.Raw})
			out := strings.TrimSpace(stringValue(item["aggregated_output"]))
			blocks = append(blocks, resultBlockFor(id, pendingTool{Name: "Bash", Kind: KindCommand}, out, entry.Timestamp, codexItemFailed(item), entry.Raw))
		case "function_call":
			id := stringValue(item["id"])
			if id == "" {
				id = stringValue(item["call_id"])
			}
			name := stringValue(item["name"])
			args := stringValue(item["arguments"])
			kind, displayName, input := codexCallShape(name, args)
			blocks = append(blocks, Block{Kind: kind, Role: "assistant", ToolID: id, ToolName: displayName, ToolInput: input, Timestamp: entry.Timestamp, IsError: stringValue(item["status"]) == "failed", Raw: entry.Raw})
			pending[id] = pendingTool{Name: displayName, Kind: kind}
			if output, ok := item["output"]; ok && output != nil {
				out, exitCode := customToolOutput(output)
				blocks = append(blocks, resultBlockFor(id, pending[id], out, entry.Timestamp, codexItemFailed(item) || exitCode != 0, entry.Raw))
			}
		}
	}
	return blocks
}

func parseCodexLegacy(entries []jsonLine) []Block {
	var blocks []Block
	pending := map[string]pendingTool{}
	directResults := map[string]bool{}
	seenEvents := map[string]bool{}
	var eventBlocks []int
	inTurn := false
	for _, entry := range entries {
		switch entry.Type {
		case "event_msg":
			var payload map[string]any
			if json.Unmarshal(entry.Payload, &payload) != nil {
				continue
			}
			switch stringValue(payload["type"]) {
			case "task_started":
				inTurn = true
			case "task_complete":
				inTurn = false
			case "user_message":
				text := extractCodexUserText(stringValue(payload["message"]))
				if text != "" {
					blocks = append(blocks, Block{Kind: KindUser, Role: "user", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
				}
			case "item_completed":
				item := mapValue(payload["item"])
				id := stringValue(item["id"])
				if id != "" && seenEvents[id] {
					continue
				}
				activity := codexCompletedToolBlocks(entry, item)
				if len(activity) > 0 {
					if id != "" {
						eventBlocks = append(eventBlocks, len(blocks))
						seenEvents[id] = true
					}
					blocks = append(blocks, activity...)
				}
			}
		case "response_item":
			if !inTurn {
				continue
			}
			var payload map[string]any
			if json.Unmarshal(entry.Payload, &payload) != nil {
				continue
			}
			ptype := stringValue(payload["type"])
			switch ptype {
			case "message":
				role := stringValue(payload["role"])
				if role == "developer" {
					continue
				}
				text := textFromCodexContent(payload["content"], role == "user")
				if text == "" {
					continue
				}
				if role == "user" {
					blocks = append(blocks, Block{Kind: KindUser, Role: "user", Text: extractCodexUserText(text), Timestamp: entry.Timestamp, Raw: entry.Raw})
				} else if role == "assistant" {
					blocks = append(blocks, Block{Kind: KindAssistant, Role: "assistant", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
				}
			case "reasoning":
				text := reasoningText(payload)
				if text != "" {
					blocks = append(blocks, Block{Kind: KindThinking, Role: "assistant", Text: text, Timestamp: entry.Timestamp, Raw: entry.Raw})
				}
			case "function_call":
				id := stringValue(payload["call_id"])
				kind, displayName, input := codexCallShape(stringValue(payload["name"]), stringValue(payload["arguments"]))
				blocks = append(blocks, Block{Kind: kind, Role: "assistant", ToolID: id, ToolName: displayName, ToolInput: input, Timestamp: entry.Timestamp, Raw: entry.Raw})
				pending[id] = pendingTool{Name: displayName, Kind: kind}
			case "custom_tool_call":
				id := stringValue(payload["call_id"])
				name := stringValue(payload["name"])
				inputText := stringValue(payload["input"])
				kind, displayName, input := codexCustomToolShape(name, inputText)
				blocks = append(blocks, Block{Kind: kind, Role: "assistant", ToolID: id, ToolName: displayName, ToolInput: input, Timestamp: entry.Timestamp, Raw: entry.Raw})
				pending[id] = pendingTool{Name: displayName, Kind: kind}
			case "function_call_output", "custom_tool_call_output":
				id := stringValue(payload["call_id"])
				if id == "" {
					id = stringValue(payload["id"])
				}
				directResults[id] = true
				out, exitCode := customToolOutput(payload["output"])
				pt := pending[id]
				if name := stringValue(payload["name"]); pt.Name == "" && name != "" {
					pt = pendingTool{Name: name, Kind: toolCallKind(name)}
				}
				failed := exitCode != 0
				if raw, ok := payload["output"].(string); ok && ptype == "function_call_output" {
					out = cleanCodexOutput(raw)
					failed = strings.Contains(raw, "Process exited with code") && !strings.Contains(raw, "code 0")
				}
				blocks = append(blocks, resultBlockFor(id, pt, out, entry.Timestamp, failed, entry.Raw))
			}
		}
	}
	return mergeCodexToolActivity(blocks, eventBlocks, pending, directResults)
}

func readJSONLines(data []byte) ([]jsonLine, error) {
	var entries []jsonLine
	err := scanJSONLines(data, func(entry jsonLine) {
		entry.Raw = bytes.Clone(entry.Raw)
		entries = append(entries, entry)
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// scanJSONLines lends the raw bytes to visit until the next scan.
func scanJSONLines(data []byte, visit func(jsonLine)) error {
	// Short malformed records are already ignored below. Check an oversized
	// unterminated tail first so it cannot trip the scanner's token limit.
	if len(data) >= maxJSONLineSize && data[len(data)-1] != '\n' {
		start := bytes.LastIndexByte(data, '\n') + 1
		if len(data)-start >= maxJSONLineSize && !json.Valid(data[start:]) {
			data = data[:start]
		}
	}
	s := bufio.NewScanner(bytes.NewReader(data))
	buf := make([]byte, 0, 1024*1024)
	s.Buffer(buf, maxJSONLineSize)
	lineNumber := 0
	for s.Scan() {
		lineNumber++
		line := bytes.TrimSpace(s.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry jsonLine
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		entry.Raw = line
		entry.Line = lineNumber
		visit(entry)
	}
	return s.Err()
}

func decodeContentArray(raw json.RawMessage) []contentBlock {
	var arr []contentBlock
	_ = json.Unmarshal(raw, &arr)
	return arr
}

func isJSONString(raw json.RawMessage) bool {
	var s string
	return json.Unmarshal(raw, &s) == nil
}

func readJSONString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func toolResultText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []contentBlock
	if json.Unmarshal(raw, &parts) == nil {
		texts := make([]string, 0, len(parts))
		for _, p := range parts {
			switch p.Type {
			case "text":
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			case "image":
				texts = append(texts, imageAttachment)
			case "tool_reference":
				texts = append(texts, "[Tool reference: "+p.ToolName+"]")
			}
		}
		return strings.Join(texts, "\n")
	}
	return string(raw)
}

func toolCallKind(name string) Kind {
	n := strings.ToLower(name)
	if n == "bash" || n == "shell" || n == "exec" || n == "exec_command" || n == "command_execution" {
		return KindCommand
	}
	return KindToolCall
}

func resultBlockFor(id string, pt pendingTool, text, ts string, isErr bool, raw json.RawMessage) Block {
	kind := KindToolResult
	if pt.Kind == KindCommand {
		kind = KindCommandResult
	}
	return Block{Kind: kind, Role: "tool", ToolID: id, ToolName: pt.Name, Text: strings.TrimSpace(text), Timestamp: ts, IsError: isErr, Raw: raw}
}

func codexCallShape(name, args string) (Kind, string, map[string]any) {
	input := map[string]any{}
	if args != "" {
		if err := json.Unmarshal([]byte(args), &input); err != nil {
			input = map[string]any{"raw": args}
		}
	}
	if name == "exec_command" {
		cmd := stringValue(input["cmd"])
		if workdir := stringValue(input["workdir"]); workdir != "" && cmd != "" {
			cmd = "cd " + workdir + " && " + cmd
		}
		return KindCommand, "Bash", map[string]any{"command": cmd}
	}
	if name == "apply_patch" {
		kind, display, parsed := codexCustomToolShape(name, args)
		return kind, display, parsed
	}
	return toolCallKind(name), name, input
}

func codexCustomToolShape(name, inputText string) (Kind, string, map[string]any) {
	if name == "apply_patch" {
		parsed := parseCodexPatch(inputText)
		display := "Edit"
		if v, _ := parsed["is_new"].(bool); v {
			display = "Write"
		}
		return KindToolCall, display, parsed
	}
	return toolCallKind(name), name, map[string]any{"raw": inputText}
}

func parseCodexPatch(patch string) map[string]any {
	lines := strings.Split(patch, "\n")
	filePath := ""
	isNew := false
	oldLines := []string{}
	newLines := []string{}
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "*** Begin Patch"), strings.HasPrefix(line, "*** End Patch"):
			continue
		case strings.HasPrefix(line, "*** Add File:"):
			filePath = strings.TrimSpace(strings.TrimPrefix(line, "*** Add File:"))
			isNew = true
			continue
		case strings.HasPrefix(line, "*** Update File:"):
			filePath = strings.TrimSpace(strings.TrimPrefix(line, "*** Update File:"))
			isNew = false
			continue
		case strings.HasPrefix(line, "@@"):
			continue
		case strings.HasPrefix(line, "+"):
			newLines = append(newLines, strings.TrimPrefix(line, "+"))
		case strings.HasPrefix(line, "-"):
			oldLines = append(oldLines, strings.TrimPrefix(line, "-"))
		default:
			oldLines = append(oldLines, line)
			newLines = append(newLines, line)
		}
	}
	out := map[string]any{"file_path": filePath, "is_new": isNew}
	if isNew {
		out["content"] = strings.Join(newLines, "\n")
	} else {
		out["old_string"] = strings.Join(oldLines, "\n")
		out["new_string"] = strings.Join(newLines, "\n")
	}
	return out
}

func customToolOutput(v any) (string, int) {
	switch x := v.(type) {
	case nil:
		return "", 0
	case string:
		return strings.TrimSpace(x), 0
	case []any:
		return codexResultContent(x), 0
	case map[string]any:
		if _, ok := x["output"]; !ok {
			return stringValue(x), 0
		}
		out := stringValue(x["output"])
		exitCode := 0
		if md, ok := x["metadata"].(map[string]any); ok {
			exitCode = int(numberValue(md["exit_code"]))
		}
		return strings.TrimSpace(out), exitCode
	default:
		b, _ := json.Marshal(v)
		return strings.TrimSpace(string(b)), 0
	}
}

func textFromCodexContent(v any, input bool) string {
	arr, ok := v.([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		t := stringValue(m["type"])
		switch {
		case input && t == "input_text", !input && t == "output_text":
			parts = append(parts, stringValue(m["text"]))
		case t == "input_image", t == "output_image":
			parts = append(parts, imageAttachment)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func reasoningText(m map[string]any) string {
	if text := strings.TrimSpace(stringValue(m["text"])); text != "" {
		return text
	}
	if content, ok := m["content"].(string); ok && strings.TrimSpace(content) != "" {
		return content
	}
	if summary, _ := m["summary"].([]any); len(summary) > 0 {
		if text := codexResultContent(summary); text != "" {
			return text
		}
	}
	content, _ := m["content"].([]any)
	return codexResultContent(content)
}

func extractCodexUserText(text string) string {
	const marker = "## My request for Codex:"
	if idx := strings.Index(text, marker); idx >= 0 {
		return strings.TrimSpace(text[idx+len(marker):])
	}
	const marker2 = "## My request for Codex"
	if idx := strings.Index(text, marker2); idx >= 0 {
		after := text[idx+len(marker2):]
		return strings.TrimSpace(strings.TrimLeft(after, ": \t\n"))
	}
	return strings.TrimSpace(text)
}

func cleanShellCommand(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	cmd = strings.TrimPrefix(cmd, "/bin/bash -lc ")
	cmd = strings.Trim(cmd, "'\"")
	return cmd
}

func cleanCodexOutput(output string) string {
	lines := strings.Split(output, "\n")
	var kept []string
	for _, line := range lines {
		if strings.HasPrefix(line, "Chunk ID:") || strings.HasPrefix(line, "Wall time:") || strings.HasPrefix(line, "Process exited with code") || strings.HasPrefix(line, "Original token count:") || line == "Output:" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func stringValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	case nil:
		return ""
	default:
		b, _ := json.Marshal(x)
		if string(b) == "null" {
			return ""
		}
		return string(b)
	}
}

func numberValue(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	default:
		return 0
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
