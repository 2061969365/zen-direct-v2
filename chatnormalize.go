package main

// chat 出站请求的 content 规范化。
//
// 背景（2026-12-07，DSH + subq-savant-1.4-free）：
//
// 新一代 agent 客户端（DSH / Claude Code 等）把 assistant 消息写成
// content 数组形态：
//
//	{"role":"assistant","content":[
//	   {"type":"text","text":"Hi!"},
//	   {"type":"reasoning","text":""},
//	   {"type":"tool-call","id":"call_x","name":"write","arguments":"..."}]}
//
// 这是 Anthropic / 内部统一表示，不是 OpenAI chat 规范。上游免费层里
// 有一部分模型（实测 subq-savant-1.4-free）严格按 OpenAI chat 校验，
// 直接 400：
//
//	messages[6].content[1].type: content type reasoning is not portable
//	messages[8].content[0].type: content type tool-call is not portable
//
// 更早的同类报错（同一根因的另一种表现）：
//
//	Validation failed: input/11/output: must be string;
//	input/11/output: must be array; input/11/output: must match a schema in anyOf
//
// 网关是唯一能兜住的位置：出站前把 content 数组压成 OpenAI chat 规范——
// 文本拼成字符串、reasoning 丢弃、tool-call 提到顶层 tool_calls。

import (
	"encoding/json"
	"strings"
)

// normalizeChatMessages 把 chat 请求里的 messages 规范成 OpenAI chat 规范形态。
//
// 只做「数组 → 规范」的降级，不改变已是规范形态的消息（纯字符串 content
// 或已有 tool_calls 的），保证幂等。
//
// 返回是否发生改动。
func normalizeChatMessages(payload map[string]any) bool {
	messages, ok := payload["messages"].([]any)
	if !ok || len(messages) == 0 {
		return false
	}
	changed := false
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, isArray := msg["content"].([]any)
		if !isArray {
			continue
		}
		role := asStr(msg["role"])

		var texts []string
		var toolCalls []any
		var images []any

		for _, rawBlock := range content {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				// 非对象块：能转字符串就拼进去，否则丢弃。
				if s := asStr(rawBlock); s != "" {
					texts = append(texts, s)
				}
				continue
			}
			switch asStr(block["type"]) {
			case "text", "input_text", "output_text":
				if t := asStr(block["text"]); t != "" {
					texts = append(texts, t)
				}
			case "reasoning", "thinking", "reasoning_content":
				// 上游不接受 content 数组里的 reasoning 块。它是模型自己的
				// 思考痕迹，对下一轮没有语义贡献（真正的多轮依赖是文本与
				// 工具调用），直接丢弃最安全。
			case "tool-call", "tool_call", "function_call":
				callID := firstNonEmpty(asStr(block["id"]), asStr(block["call_id"]))
				name := firstNonEmpty(asStr(block["name"]), asStr(block["toolName"]))
				args := firstNonEmpty(asStr(block["arguments"]), asStr(block["input"]))
				if name == "" {
					continue
				}
				toolCalls = append(toolCalls, map[string]any{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": canonicalArguments(args),
					},
				})
			case "image_url", "input_image":
				iu := block["image_url"]
				if s, ok := iu.(string); ok {
					iu = map[string]any{"url": s}
				}
				url := getStr(asMap(iu), "url")
				if url == "" {
					url = asStr(block["url"])
				}
				if url != "" {
					images = append(images, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": url},
					})
				}
			case "tool_result", "tool-result":
				// assistant 消息里不该出现 tool_result；忽略。
			}
		}

		// 记录改动前形态，用于精确判定是否真的发生变化
		// （带图消息会被原样保留，不能仅凭「走过这个分支」就报改动）。
		beforeContent, _ := json.Marshal(msg["content"])
		beforeCalls, _ := json.Marshal(msg["tool_calls"])

		// 组装规范 content。
		switch {
		case len(images) > 0:
			// 有图片时保留数组形态（OpenAI 多模态要求），文本在前。
			parts := make([]any, 0, len(texts)+len(images))
			if joined := strings.Join(texts, ""); joined != "" {
				parts = append(parts, map[string]any{"type": "text", "text": joined})
			}
			parts = append(parts, images...)
			msg["content"] = parts
		case len(texts) > 0:
			msg["content"] = strings.Join(texts, "")
		default:
			// 没有文本：assistant 带工具调用时按 OpenAI 惯例置 null。
			if len(toolCalls) > 0 || role == "assistant" {
				msg["content"] = nil
			} else {
				msg["content"] = ""
			}
		}

		// tool-call 提到顶层，与已有 tool_calls 合并（已有优先，避免重复）。
		if len(toolCalls) > 0 {
			existing, _ := msg["tool_calls"].([]any)
			if len(existing) == 0 {
				msg["tool_calls"] = toolCalls
			} else {
				seen := map[string]bool{}
				for _, rawCall := range existing {
					call := asMap(rawCall)
					if id := asStr(call["id"]); id != "" {
						seen[id] = true
					}
				}
				for _, rawCall := range toolCalls {
					call := asMap(rawCall)
					if id := asStr(call["id"]); id != "" && seen[id] {
						continue
					}
					existing = append(existing, rawCall)
				}
				msg["tool_calls"] = existing
			}
		}

		// 只有 content 或 tool_calls 真的变了才算改动。
		afterContent, _ := json.Marshal(msg["content"])
		afterCalls, _ := json.Marshal(msg["tool_calls"])
		if string(beforeContent) != string(afterContent) ||
			string(beforeCalls) != string(afterCalls) {
			changed = true
		}
	}
	return changed
}

// normalizeChatToolMessages 处理 role=tool 的 content 数组：
// OpenAI chat 规范里 tool 消息的 content 必须是字符串。
func normalizeChatToolMessages(payload map[string]any) bool {
	messages, ok := payload["messages"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok || asStr(msg["role"]) != "tool" {
			continue
		}
		content, isArray := msg["content"].([]any)
		if !isArray {
			continue
		}
		var texts []string
		for _, rawBlock := range content {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				if s := asStr(rawBlock); s != "" {
					texts = append(texts, s)
				}
				continue
			}
			if t := asStr(block["text"]); t != "" {
				texts = append(texts, t)
				continue
			}
			if t := asStr(block["content"]); t != "" {
				texts = append(texts, t)
			}
		}
		msg["content"] = strings.Join(texts, "")
		changed = true
	}
	return changed
}

// normalizeChatOutbound 是 chat 出站前的统一入口。
// 返回是否改动，供日志统计。
func normalizeChatOutbound(payload map[string]any) bool {
	changed := normalizeChatMessages(payload)
	if normalizeChatToolMessages(payload) {
		changed = true
	}
	return changed
}

// chatHasPortableContent 报告 messages 里是否还有 content 数组（用于日志判断）。
func chatHasPortableContent(payload map[string]any) bool {
	messages, _ := payload["messages"].([]any)
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, isArray := msg["content"].([]any); isArray {
			return true
		}
	}
	return false
}
