package main

// chat 流式出口的两条硬不变量：每个 tool_call 必须有非空 name 与非空 id。
//
// 现场缺陷（2026-11-25 DSH 会话损坏报告）：
//
// 上游 free 层在并行工具调用时，第 2 个及之后的调用只发 arguments 帧，
// 既没有 name 也没有 id。网关原有的三道兜底只补 name、从不补 id：
//
//	sanitizeStreamFrame        name 空 → "unknown_tool"（占位名）
//	backfillMissingToolNames   按 arguments 形状反推真实名（推不出则丢弃）
//	sanitizeResponseBodyTools  非流式，同样只补 name
//
// 于是客户端拿到 {"function":{"name":"unknown_tool"},"index":1}（无 id），
// DSH 落盘时因 `tool call id requires a nonempty string` 判整份会话损坏。
//
// 本文件补上 id 不变量，并把「名字还原不出时怎么办」做成可切换策略：
//
//	drop   （默认，方案 A）丢弃该调用，记日志。客户端少一个调用，下一轮可重试。
//	error  （方案 B）整轮以错误帧结束，客户端明确失败并重试。
//
// 策略用 ZEN_UNRESOLVED_TOOL=drop|error 切换，便于 A/B 对比。

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

// unresolvedToolPolicy 是名字还原不出时的处理策略。
type unresolvedToolPolicy int

const (
	// policyDrop 丢弃该调用（方案 A）。缺一个调用好过整轮失败。
	policyDrop unresolvedToolPolicy = iota
	// policyError 整轮以错误帧结束（方案 B）。让客户端明确感知失败并重试。
	policyError
)

// unresolvedToolMode 读 ZEN_UNRESOLVED_TOOL，默认 drop。
func unresolvedToolMode() unresolvedToolPolicy {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZEN_UNRESOLVED_TOOL"))) {
	case "error", "fail", "b":
		return policyError
	}
	return policyDrop
}

// toolCallIDStore 保证同一 index 的所有帧共用一个 id，不同 index 的 id 唯一。
// 按请求生命周期存在 renamer 上，不跨响应（跨响应复用会撞）。
type toolCallIDStore struct {
	byKey map[string]string
	used  map[string]bool
	seq   int
}

func newToolCallIDStore() *toolCallIDStore {
	return &toolCallIDStore{byKey: map[string]string{}, used: map[string]bool{}}
}

// idFor 返回某个 key 的稳定 id；首次调用时生成。
func (store *toolCallIDStore) idFor(key string) string {
	if id := store.byKey[key]; id != "" {
		return id
	}
	var id string
	for {
		store.seq++
		id = "call_bf_" + randomHex(8)
		if !store.used[id] {
			break
		}
	}
	store.used[id] = true
	store.byKey[key] = id
	return id
}

// remember 登记上游给的 id，后续同 key 的帧复用它。
func (store *toolCallIDStore) remember(key, id string) {
	if key == "" || id == "" {
		return
	}
	if existing := store.byKey[key]; existing != "" && existing != id {
		// 上游给同一 index 两个不同 id：保留先到的，避免同一调用两个 id。
		return
	}
	store.byKey[key] = id
	store.used[id] = true
}

// randomHex 返回 n 字节的随机十六进制串；rand 失败时退回序号。
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%08x", n)
}

// frameToolCallFix 描述一帧的修补动作。
type frameToolCallFix struct {
	filledNames int
	filledIDs   int
	dropped     int
	unresolved  []string // 还原不出名字的调用（用于 error 策略）
}

// enforceToolCallInvariants 是 chat 流式帧的最后一道出口：
//
//  1. 每个 tool_call 必须有非空 id（缺失则按 index 生成并复用）
//  2. 每个 tool_call 必须有非空 name
//       有 name            → 记住 index→name
//       缺 name            → 先查记忆，再按 arguments 形状反推
//       都推不出          → 按策略丢弃（drop）或标记为整轮失败（error）
//  3. 绝不下发 unknown_tool 这类占位名
//
// 返回处理后的帧与统计；policy 为 error 且出现还原失败时，第三返回值给出
// 需要上报的错误文本（空字符串表示无错误）。
func enforceToolCallInvariants(
	frame []byte,
	schemas *toolSchemaIndex,
	seenNames map[int]string,
	ids *toolCallIDStore,
	policy unresolvedToolPolicy,
) ([]byte, frameToolCallFix, string) {
	fix := frameToolCallFix{}
	if len(frame) == 0 {
		return frame, fix, ""
	}
	trimmed := trimDataPrefix(frame)
	if len(trimmed) == 0 || trimmed[0] != '{' || !containsBytes(trimmed, `"tool_calls"`) {
		return frame, fix, ""
	}
	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return frame, fix, ""
	}
	choices, ok := payload["choices"].([]any)
	if !ok {
		return frame, fix, ""
	}

	changed := false
	for _, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			continue
		}
		choiceIndex := choice["index"]
		container, _ := choice["delta"].(map[string]any)
		if container == nil {
			container, _ = choice["message"].(map[string]any)
		}
		if container == nil {
			continue
		}
		calls, ok := container["tool_calls"].([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(calls))
		for position, rawCall := range calls {
			call, ok := rawCall.(map[string]any)
			if !ok {
				kept = append(kept, rawCall)
				continue
			}
			index := -1
			if number, ok := call["index"].(float64); ok {
				index = int(number)
			}
			key := toolCallKey(choiceIndex, index, position)

			// —— name 不变量 ——
			fn, _ := call["function"].(map[string]any)
			name := ""
			if fn != nil {
				name, _ = fn["name"].(string)
			}
			name = strings.TrimSpace(name)
			if isPlaceholderToolName(name) {
				name = "" // 占位名等同于缺失，交给下面的推断
			}
			if name != "" {
				if index >= 0 && seenNames != nil {
					seenNames[index] = name
				}
			} else if fn != nil {
				if index >= 0 && seenNames != nil {
					if known := seenNames[index]; known != "" {
						fn["name"] = known
						fix.filledNames++
						changed = true
						name = known
					}
				}
				if name == "" {
					args, _ := fn["arguments"].(string)
					guessed, ok := schemas.resolve(args)
					if !ok {
						// 名字彻底还原不出。
						fix.unresolved = append(fix.unresolved, key)
						if policy == policyDrop {
							log.Printf("[shape] 丢弃名字无法还原的 tool_call index=%d argsLen=%d key=%s",
								index, len(args), key)
							fix.dropped++
							changed = true
							continue
						}
						// error 策略：也不下发残缺调用，只让上层发错误帧。
						// 下发坏数据 + 错误帧会让客户端两难（既收到半成品又收到失败）。
						changed = true
						continue
					}
					fn["name"] = guessed
					if index >= 0 && seenNames != nil {
						seenNames[index] = guessed
					}
					fix.filledNames++
					changed = true
					name = guessed
				}
			}

			// —— id 不变量 ——
			existingID := strings.TrimSpace(asStr(call["id"]))
			if existingID != "" {
				ids.remember(key, existingID)
			} else {
				call["id"] = ids.idFor(key)
				fix.filledIDs++
				changed = true
			}
			if _, exists := call["type"]; !exists {
				call["type"] = "function"
				changed = true
			}
			kept = append(kept, call)
		}
		container["tool_calls"] = kept
	}

	// errText 与 changed 无关：error 策略下即使帧内容没变也要上报，
	// 否则调用方无法据此发错误帧。
	errText := ""
	if policy == policyError && len(fix.unresolved) > 0 {
		errText = "upstream parallel tool call missing function.name; cannot recover"
	}
	if !changed {
		return frame, fix, errText
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return frame, fix, errText
	}
	return restoreDataPrefix(frame, encoded), fix, errText
}

// toolCallKey 生成本帧内某个 tool_call 的稳定键。
// index 是首选（同 index 跨帧必须同 id）；无 index 时退到数组位置。
func toolCallKey(choiceIndex any, index, position int) string {
	if index >= 0 {
		return fmt.Sprint(choiceIndex) + ":i:" + fmt.Sprint(index)
	}
	return fmt.Sprint(choiceIndex) + ":p:" + fmt.Sprint(position)
}

// isPlaceholderToolName 报告该名字是否只是占位，不代表真实工具。
func isPlaceholderToolName(name string) bool {
	switch name {
	case "", responseToolNameFallback, responseToolNameSingular:
		return true
	}
	return false
}

// responseToolNameSingular 是历史遗留的另一个占位名（旧版本用过），
// 一并视为不可信，避免老数据回放时被当成真实工具。
const responseToolNameSingular = "unknown"

// errorFrameForUnresolvedTool 生成 chat 协议的整轮失败帧（方案 B）。
// 用 choices:[] + error 字段，与 pipeSSEFor 的截断错误帧保持同一形态，
// 客户端据此判定本轮失败并重试。
func errorFrameForUnresolvedTool(model string) []byte {
	frame, _ := json.Marshal(map[string]any{
		"id":      newID("chatcmpl-"),
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{},
		"error": map[string]any{
			"message": "upstream parallel tool call missing function.name; cannot recover",
			"type":    "upstream_error",
			"code":    "unresolved_tool_name",
		},
	})
	return append(append([]byte("data: "), frame...), '\n', '\n')
}
