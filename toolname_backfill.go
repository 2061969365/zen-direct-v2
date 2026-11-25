package main

// 并行工具调用的 name 补齐。
//
// 背景（2026-11-22 抓包实证）：
//
// 上游 opencode.ai 免费层在模型并行发起多个工具调用时，只有第一个调用带
// 起始帧（含 function.name），第二个及以后只发 arguments 帧，name 永久丢失。
// 实测原始流（ZCode 56 工具，模型 reasoning 原文 "Let me do those in parallel:"）：
//
//	帧61   idx=0  name="Read"    args={"file_path":...}
//	帧62-72        空 delta × 11
//	帧73   idx=1  name=（缺失）  args={"command":"powershell ..."}
//	帧74   finish_reason="tool_calls"
//
// 全流扫描：有 name 的 index 只有 [0]，无名 index 是 {1: 319 字节}。
//
// 客户端侧（vercel-ai StreamingToolCallTracker）：
//
//	resolveToolCall 对未见过的 index 返回 { kind:'new' }
//	processNewToolCall 里 if (name == null) throw InvalidResponseDataError
//	  → `Expected 'function.name' to be a string.`
//
// 它的 hasBlankName 只拦空字符串 ""，不拦 undefined，所以整轮崩溃。
//
// 网关是唯一能修的位置：用 arguments 的键形状反推工具名补上。

import (
	"encoding/json"
	"log"
	"os"
	"sort"
	"strings"
)

// toolSchemaIndex 记录本次请求声明的工具：名字 → 参数 schema 的顶层键集合与必填键。
// 用于按 arguments 形状反推工具名。
type toolSchemaIndex struct {
	byName map[string]*toolSchemaSig
}

type toolSchemaSig struct {
	required []string
	props    []string
}

// newToolSchemaIndex 从请求的 tools 数组建索引。
func newToolSchemaIndex(tools []any, protocol Format) *toolSchemaIndex {
	index := &toolSchemaIndex{byName: map[string]*toolSchemaSig{}}
	for _, raw := range tools {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := entryToolName(entry, protocol)
		if name == "" {
			continue
		}
		container := entry
		if protocol == FmtChat {
			if fn, ok := entry["function"].(map[string]any); ok {
				container = fn
			}
		}
		params, _ := container["parameters"].(map[string]any)
		props, _ := params["properties"].(map[string]any)
		sig := &toolSchemaSig{}
		for key := range props {
			sig.props = append(sig.props, key)
		}
		sort.Strings(sig.props)
		for _, raw := range asArr(params["required"]) {
			if text, ok := raw.(string); ok {
				sig.required = append(sig.required, text)
			}
		}
		sort.Strings(sig.required)
		index.byName[name] = sig
	}
	return index
}

// resolve 按 arguments 的键集合推断工具名。
//
// 判据从严到宽，只在**唯一命中**时返回名字；多个候选一律放弃，
// 宁可丢弃该调用也不下发猜错的名字（错名比缺名更糟：客户端会派发到错误工具）。
func (index *toolSchemaIndex) resolve(arguments string) (string, bool) {
	if index == nil || len(index.byName) == 0 {
		return "", false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(arguments)), &parsed); err != nil {
		// arguments 还没流完（分片流常见）：无法判定，放弃。
		return "", false
	}
	keys := make([]string, 0, len(parsed))
	for key := range parsed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return "", false
	}

	// 一级：必填键完全吻合，且 schema 里的必填键全部出现。
	var exact []string
	for name, sig := range index.byName {
		if len(sig.required) == 0 {
			continue
		}
		matched := true
		for _, need := range sig.required {
			if _, ok := parsed[need]; !ok {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		// arguments 的键必须都在 schema 里（防止把额外字段当成匹配依据）。
		extra := false
		for _, key := range keys {
			if !containsString(sig.props, key) {
				extra = true
				break
			}
		}
		if extra {
			continue
		}
		exact = append(exact, name)
	}
	if len(exact) == 1 {
		return exact[0], true
	}

	// 二级：键集合是某工具 props 的子集，且该工具必填键被覆盖。
	var loose []string
	for name, sig := range index.byName {
		subset := true
		for _, key := range keys {
			if !containsString(sig.props, key) {
				subset = false
				break
			}
		}
		if !subset {
			continue
		}
		loose = append(loose, name)
	}
	if len(loose) == 1 {
		return loose[0], true
	}
	return "", false
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// nameBackfillMode 报告是否启用缺名补齐，默认开启。
func nameBackfillMode() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZEN_NAME_BACKFILL"))) {
	case "0", "off", "false", "no":
		return false
	}
	return true
}

// backfillMissingToolNames 给流式帧里缺 function.name 的 tool_call 补名字。
//
// 只处理 chat 形态（choices[].delta.tool_calls[]）。推断不出来就删掉该
// tool_call —— 缺一个调用好过整轮崩溃；客户端下一轮会重试。
// 返回处理后的帧与补名/丢弃计数。
func backfillMissingToolNames(frame []byte, schemas *toolSchemaIndex, seen map[int]string) ([]byte, int, int) {
	if len(frame) == 0 || !nameBackfillMode() || schemas == nil {
		return frame, 0, 0
	}
	trimmed := trimDataPrefix(frame)
	if len(trimmed) == 0 || trimmed[0] != '{' || !containsBytes(trimmed, `"tool_calls"`) {
		return frame, 0, 0
	}
	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return frame, 0, 0
	}
	choices, ok := payload["choices"].([]any)
	if !ok {
		return frame, 0, 0
	}
	filled, dropped := 0, 0
	changed := false
	for _, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		calls, ok := delta["tool_calls"].([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(calls))
		for _, rawCall := range calls {
			call, ok := rawCall.(map[string]any)
			if !ok {
				kept = append(kept, rawCall)
				continue
			}
			index := -1
			if number, ok := call["index"].(float64); ok {
				index = int(number)
			}
			fn, _ := call["function"].(map[string]any)
			name := ""
			if fn != nil {
				name, _ = fn["name"].(string)
			}
			name = strings.TrimSpace(name)
			if name != "" {
				// 有名字：记住，供后续续帧使用。
				if index >= 0 && seen != nil {
					seen[index] = name
				}
				kept = append(kept, call)
				continue
			}
			if fn == nil {
				kept = append(kept, call)
				continue
			}
			// 缺名字：先查同 index 是否已有名字（正常续帧不该走到这里）。
			if index >= 0 && seen != nil {
				if known := seen[index]; known != "" {
					fn["name"] = known
					filled++
					changed = true
					kept = append(kept, call)
					continue
				}
			}
			// 用 arguments 形状反推。
			args, _ := fn["arguments"].(string)
			guessed, ok := schemas.resolve(args)
			if !ok {
				log.Printf("[shape] 丢弃无法推断名字的 tool_call index=%d argsLen=%d", index, len(args))
				dropped++
				changed = true
				continue
			}
			fn["name"] = guessed
			if index >= 0 && seen != nil {
				seen[index] = guessed
			}
			if _, exists := call["type"]; !exists {
				call["type"] = "function"
			}
			log.Printf("[shape] 补齐缺失的工具名 index=%d name=%q（上游并行调用漏发起始帧）", index, guessed)
			filled++
			changed = true
			kept = append(kept, call)
		}
		delta["tool_calls"] = kept
	}
	if !changed {
		return frame, 0, 0
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return frame, 0, 0
	}
	return restoreDataPrefix(frame, encoded), filled, dropped
}

// trimDataPrefix 剥掉可能的 `data:` 前缀与空白。
func trimDataPrefix(frame []byte) []byte {
	text := strings.TrimSpace(string(frame))
	text = strings.TrimPrefix(text, "data:")
	return []byte(strings.TrimSpace(text))
}

// restoreDataPrefix 按原帧的形态把 JSON 装回去（保留 data: 前缀与换行）。
func restoreDataPrefix(original, encoded []byte) []byte {
	text := string(original)
	hasData := strings.HasPrefix(strings.TrimSpace(text), "data:")
	suffix := ""
	if strings.HasSuffix(text, "\n\n") {
		suffix = "\n\n"
	} else if strings.HasSuffix(text, "\n") {
		suffix = "\n"
	}
	if hasData {
		return []byte("data: " + string(encoded) + suffix)
	}
	return []byte(string(encoded) + suffix)
}

func containsBytes(haystack []byte, needle string) bool {
	return strings.Contains(string(haystack), needle)
}

// hasTools 报告索引里是否有任何工具（空索引时无需进管线）。
func (index *toolSchemaIndex) hasTools() bool {
	return index != nil && len(index.byName) > 0
}
