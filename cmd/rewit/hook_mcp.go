package main

import (
	"encoding/json"
	"strings"
)

const (
	maxMCPInputBytes   = 2048
	maxMCPOutputBytes  = 2048
	maxMCPPreviewBytes = 512
	maxMCPResultItems  = 5
)

// normalizeHookTool resolves lazy MCP wrappers (`call_mcp_tool`) into readable
// `<server>/<tool>` names and distills MCP payloads (geminy, vtxse, vtxpack, etc.)
// so tool_io.jsonl stays compact and free of base64/oversized blobs.
// Non-MCP tools (edit_file, write_file, run_command, etc.) pass through unchanged.
func normalizeHookTool(toolName, toolInput, toolOutput string) (string, string, string) {
	if toolName == "" {
		return toolName, toolInput, toolOutput
	}

	serverName := ""
	innerTool := ""
	unwrappedInput := toolInput
	isMCP := false

	if toolName == "call_mcp_tool" {
		isMCP = true
		var wrapper struct {
			ServerName string          `json:"ServerName"`
			ServerSnk  string          `json:"server_name"`
			ServerLow  string          `json:"serverName"`
			ToolName   string          `json:"ToolName"`
			ToolSnk    string          `json:"tool_name"`
			ToolLow    string          `json:"toolName"`
			Arguments  json.RawMessage `json:"Arguments"`
			ArgsLow    json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal([]byte(toolInput), &wrapper); err == nil {
			serverName = strings.TrimSpace(firstNonEmpty(wrapper.ServerName, wrapper.ServerSnk, wrapper.ServerLow))
			innerTool = strings.TrimSpace(firstNonEmpty(wrapper.ToolName, wrapper.ToolSnk, wrapper.ToolLow))
			if rawArgs := firstRawString(wrapper.Arguments, wrapper.ArgsLow); rawArgs != "" {
				unwrappedInput = rawArgs
			}
		}
		switch {
		case serverName != "" && innerTool != "":
			toolName = serverName + "/" + innerTool
		case innerTool != "":
			toolName = innerTool
		}
	} else if isKnownDirectMCPTool(toolName) {
		isMCP = true
		innerTool = toolName
		serverName = inferMCPServer(toolName)
	}

	if !isMCP {
		return toolName, toolInput, toolOutput
	}

	compactIn := compactJSONOrTruncate(unwrappedInput, maxMCPInputBytes)
	compactOut := distillMCPOutput(serverName, innerTool, toolOutput)
	return toolName, compactIn, compactOut
}

func isKnownDirectMCPTool(name string) bool {
	return strings.HasPrefix(name, "term_") ||
		strings.HasPrefix(name, "vtx_") ||
		strings.HasPrefix(name, "mcp_")
}

func inferMCPServer(toolName string) string {
	switch {
	case strings.HasPrefix(toolName, "term_"):
		return "geminy"
	case toolName == "vtx_search" || toolName == "vtx_extract" || toolName == "vtx_research":
		return "vtxse"
	case strings.HasPrefix(toolName, "vtx_"):
		return "vtxpack"
	default:
		return ""
	}
}

func distillMCPOutput(serverName, toolName, rawOutput string) string {
	trimmed := strings.TrimSpace(rawOutput)
	if trimmed == "" {
		return ""
	}

	// Unwrap standard MCP content envelope: {"content":[{"type":"text","text":"..."}, {"type":"image",...}]}
	unwrapped, omittedImages := unwrapMCPContentEnvelope(trimmed)

	// Attempt to parse JSON object for domain-aware fingerprint extraction.
	var obj map[string]any
	if err := json.Unmarshal([]byte(unwrapped), &obj); err == nil && obj != nil {
		summary := extractMCPFingerprint(serverName, toolName, obj, omittedImages)
		if len(summary) > 0 {
			if encoded, err := json.Marshal(summary); err == nil {
				return truncateBytes(string(encoded), maxMCPOutputBytes)
			}
		}
		sanitized := stripLargeBlobs(obj)
		if encoded, err := json.Marshal(sanitized); err == nil {
			return truncateBytes(string(encoded), maxMCPOutputBytes)
		}
	}

	if omittedImages > 0 && unwrapped == "" {
		encoded, _ := json.Marshal(map[string]any{"images_omitted": omittedImages})
		return string(encoded)
	}
	return truncateBytes(unwrapped, maxMCPOutputBytes)
}

func unwrapMCPContentEnvelope(raw string) (string, int) {
	var env struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil || len(env.Content) == 0 {
		return raw, 0
	}

	var texts []string
	omittedImages := 0
	for _, item := range env.Content {
		switch item.Type {
		case "text":
			if t := strings.TrimSpace(item.Text); t != "" {
				texts = append(texts, t)
			}
		case "image", "audio":
			omittedImages++
		}
	}
	if len(texts) == 0 {
		return "", omittedImages
	}
	return strings.Join(texts, "\n"), omittedImages
}

func extractMCPFingerprint(serverName, toolName string, obj map[string]any, omittedImages int) map[string]any {
	if serverName == "" {
		serverName = inferMCPServer(toolName)
	}
	out := make(map[string]any)
	if omittedImages > 0 {
		out["images_omitted"] = omittedImages
	}

	copyScalarKeys := func(keys ...string) {
		for _, k := range keys {
			v, ok := obj[k]
			if !ok || v == nil {
				continue
			}
			switch val := v.(type) {
			case string:
				if strings.TrimSpace(val) != "" {
					out[k] = truncateBytes(val, maxMCPPreviewBytes)
				}
			case float64, bool:
				out[k] = val
			}
		}
	}

	switch serverName {
	case "geminy":
		copyScalarKeys("session_id", "session", "id", "cwd", "exit_code", "exitCode", "status", "state", "mem_ref", "artifact", "ref", "error")
		for _, k := range []string{"output", "stdout", "stderr", "text"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				out[k] = truncateBytes(strings.TrimSpace(s), maxMCPPreviewBytes)
			}
		}
	case "vtxse":
		copyScalarKeys("query", "url", "final_url", "title", "sha256", "evidence_hash", "quote_hash", "count", "total", "engine", "error")
		if urls := extractResultURLs(obj, maxMCPResultItems); len(urls) > 0 {
			out["top_urls"] = urls
		}
	case "vtxpack":
		copyScalarKeys("url", "title", "sha256", "hash", "evidence_hash", "path", "artifact_path", "report_path", "image_path", "out_path", "diff_score", "similarity", "changed", "session", "tab_id", "status", "error")
	}

	return out
}

func extractResultURLs(obj map[string]any, limit int) []string {
	for _, key := range []string{"results", "items", "sources", "hits"} {
		arr, ok := obj[key].([]any)
		if !ok || len(arr) == 0 {
			continue
		}
		urls := make([]string, 0, min(len(arr), limit))
		for _, raw := range arr {
			if len(urls) >= limit {
				break
			}
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			for _, uk := range []string{"url", "href", "link"} {
				if u, ok := m[uk].(string); ok && strings.TrimSpace(u) != "" {
					urls = append(urls, strings.TrimSpace(u))
					break
				}
			}
		}
		if len(urls) > 0 {
			return urls
		}
	}
	return nil
}

func stripLargeBlobs(v any) any {
	switch val := v.(type) {
	case map[string]any:
		res := make(map[string]any, len(val))
		for k, item := range val {
			lk := strings.ToLower(k)
			if lk == "data" || lk == "base64" || lk == "image_base64" || lk == "screenshot_base64" {
				if s, ok := item.(string); ok && len(s) > 256 {
					res[k] = "[blob omitted]"
					continue
				}
			}
			res[k] = stripLargeBlobs(item)
		}
		return res
	case []any:
		res := make([]any, 0, len(val))
		for _, item := range val {
			res = append(res, stripLargeBlobs(item))
		}
		return res
	case string:
		if len(val) > maxMCPPreviewBytes {
			return truncateBytes(val, maxMCPPreviewBytes)
		}
		return val
	default:
		return v
	}
}

func compactJSONOrTruncate(raw string, limit int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var anyVal any
	if err := json.Unmarshal([]byte(trimmed), &anyVal); err == nil {
		sanitized := stripLargeBlobs(anyVal)
		if encoded, err := json.Marshal(sanitized); err == nil {
			return truncateBytes(string(encoded), limit)
		}
	}
	return truncateBytes(trimmed, limit)
}

func truncateBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const suffix = "...[truncated]"
	if maxBytes <= len(suffix) {
		return s[:maxBytes]
	}
	cut := maxBytes - len(suffix)
	// Avoid splitting a multi-byte UTF-8 rune.
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut] + suffix
}
