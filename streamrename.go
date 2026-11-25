package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
)

// NewRenameStreamReader wraps an SSE stream and restores wire tool names before
// downstream parsers see them. Chat frames go through the fragment-aware
// rewriter (a name may span several chunks); other protocols use the stateless
// exact rewrite. An empty rename set returns the reader unchanged.
func NewRenameStreamReader(reader io.Reader, protocol Format, renames *ToolRenames) io.Reader {
	return NewRenameStreamReaderWithSchemas(reader, protocol, renames, nil)
}

// NewRenameStreamReaderWithSchemas 同上，并带上本次请求的工具 schema 索引，
// 用于补齐上游并行调用漏发的工具名（见 toolname_backfill.go）。
func NewRenameStreamReaderWithSchemas(reader io.Reader, protocol Format, renames *ToolRenames, schemas *toolSchemaIndex) io.Reader {
	// schemas 非空时即便 renames 为空也要进管线：透传分支（客户端工具名全在
	// 官方集合内，如 DSH 的 subagent）不会改名，但上游并行调用仍会漏发
	// name/id，出口不变量必须在那一层生效（2026-11-25 DSH 会话损坏现场）。
	if renames.Empty() && !channelModeOn() && schemas == nil {
		return reader
	}
	renamer := newStreamToolRenamer(protocol, renames)
	renamer.schemas = schemas
	return &renameStreamReader{
		buffer:  bufio.NewReaderSize(reader, 64<<10),
		renamer: renamer,
	}
}

type renameStreamReader struct {
	buffer  *bufio.Reader
	renamer *streamToolRenamer
	pending []byte
	err     error
}

func (reader *renameStreamReader) Read(data []byte) (int, error) {
	for len(reader.pending) == 0 {
		if reader.err != nil {
			return 0, reader.err
		}
		line, err := reader.buffer.ReadString('\n')
		if len(line) > 0 {
			reader.pending = reader.rewriteLine(line)
		}
		if err != nil {
			reader.err = err
			if errors.Is(err, io.EOF) {
				if final := reader.renamer.finish(); len(final) > 0 {
					if len(reader.pending) > 0 && !bytes.HasSuffix(reader.pending, []byte("\n\n")) && !bytes.HasSuffix(reader.pending, []byte("\r\n\r\n")) {
						if !bytes.HasSuffix(reader.pending, []byte("\n")) {
							reader.pending = append(reader.pending, '\n')
						}
						reader.pending = append(reader.pending, '\n')
					}
					reader.pending = append(reader.pending, final...)
				}
			}
			if len(reader.pending) == 0 {
				return 0, err
			}
		}
	}
	n := copy(data, reader.pending)
	reader.pending = reader.pending[n:]
	return n, nil
}

func (reader *renameStreamReader) rewriteLine(line string) []byte {
	body, terminator := line, ""
	if trimmed := strings.TrimSuffix(line, "\n"); trimmed != line {
		terminator = "\n"
		body = trimmed
		if trimmed = strings.TrimSuffix(body, "\r"); trimmed != body {
			terminator = "\r\n"
			body = trimmed
		}
	}
	if !strings.HasPrefix(body, "data:") {
		return []byte(line)
	}
	raw := strings.TrimSpace(strings.TrimPrefix(body, "data:"))
	if raw == "" {
		return []byte(line)
	}
	if raw == "[DONE]" {
		if final := reader.renamer.finish(); len(final) > 0 {
			return append(final, []byte(line)...)
		}
		return []byte(line)
	}
	rewritten := reader.renamer.rewriteFrame(raw)
	if string(rewritten) == raw {
		return []byte(line)
	}
	return []byte("data: " + string(rewritten) + terminator)
}

type streamToolRenameState struct {
	decided          bool
	renamed          bool
	pending          string
	pendingArguments strings.Builder
	callIndex        any
	choiceIndex      any
	modelID          string
	emitted          bool
	// suppressed 标记这条调用的名字未能还原成客户端认识的工具：名字帧不
	// 下发，后续 arguments 帧也一并吞掉，整条调用对客户端不可见。
	// 见 unresolvableToolName 的说明。
	suppressed bool
}

type streamToolRenamer struct {
	protocol  Format
	renames   *ToolRenames
	tools     map[string]*streamToolRenameState
	order     []string
	channelOn bool
	// dsml 是 DeepSeek 文本工具调用恢复器：模型把 tool call 以 <|DSML|...>
	// 标记写进正文时，从 content 分片里增量提取并还原成结构化调用。
	// 仅在请求带客户端工具（renames 非空）的 chat 流上启用。
	dsml      textToolExtractor
	dsmlOn    bool
	dsmlCalls int
	// dsmlFlushed 防止终态冲刷执行两次（finish 帧与 [DONE] 都会走到）。
	dsmlFlushed bool
	// keyAlias 把同一 tool_call 的两种 key 形态（choice:index / choice:id）
	// 都指向 canonical key，解决"首帧只有 id、后续帧只有 index"的分叉。
	keyAlias map[string]string
	// channelArgs/channelNames 累积每个 tool call 的完整 arguments/name（跨 chunk）。
	// schemas/seenNames 供并行工具调用的缺名补齐用（见 toolname_backfill.go）。
	// 按请求生命周期存在 renamer 上，不跨请求。
	schemas   *toolSchemaIndex
	seenNames map[int]string
	// ids 保证同一 index 跨帧同一个 id、不同 index 互不相同（见 toolinvariant.go）。
	ids *toolCallIDStore
	// invariantFailed 记录本轮是否出现过名字无法还原的调用（error 策略用）。
	invariantFailed bool
	channelArgs     map[string]*strings.Builder
	channelNames    map[string]string
}

// callKey 计算 canonical key：choiceIndex 前缀 + index/id。已见过的别名
// 直接解析到原 canonical，保证跨帧一致。
func (renamer *streamToolRenamer) callKey(choiceIndex, index any, id string, fallback int) string {
	ck := fmt.Sprint(choiceIndex)
	candidates := []string{}
	if index != nil {
		candidates = append(candidates, ck+":i:"+fmt.Sprint(index))
	}
	if id != "" {
		candidates = append(candidates, ck+":id:"+id)
	}
	candidates = append(candidates, ck+":n:"+fmt.Sprint(fallback))
	for _, c := range candidates {
		if canonical, ok := renamer.keyAlias[c]; ok {
			return canonical
		}
	}
	canonical := candidates[0]
	for _, c := range candidates {
		renamer.keyAlias[c] = canonical
	}
	return canonical
}

// newStreamToolRenamer 构造流式改名器；channelOn 时启用通道选择器还原。
func newStreamToolRenamer(protocol Format, renames *ToolRenames) *streamToolRenamer {
	return &streamToolRenamer{
		protocol:     protocol,
		renames:      renames,
		tools:        map[string]*streamToolRenameState{},
		keyAlias:     map[string]string{},
		channelOn:    channelModeOn(),
		dsmlOn:       protocol == FmtChat && renames != nil && !renames.Empty(),
		seenNames:    map[int]string{},
		ids:          newToolCallIDStore(),
		channelArgs:  map[string]*strings.Builder{},
		channelNames: map[string]string{},
	}
}

func (renamer *streamToolRenamer) channelName(key, fragment string) {
	prev := renamer.channelNames[key]
	renamer.channelNames[key] = mergeToolName(prev, fragment)
}

// appendDSMLCalls 把 DSML 提取出的调用以 wire 名注入 message/delta 的
// tool_calls（index 顺延、id 现签）。wire 名由随后的逐行名字还原映射回
// 客户端名。返回是否发生改动。
func (renamer *streamToolRenamer) appendDSMLCalls(message map[string]any, calls ...textToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	existing := asArr(message["tool_calls"])
	base := len(existing)
	for i, call := range calls {
		existing = append(existing, map[string]any{
			"index": base + i,
			"id":    newID("call"),
			"type":  "function",
			"function": map[string]any{
				"name":      call.Name,
				"arguments": call.Arguments,
			},
		})
	}
	message["tool_calls"] = existing
	return true
}

// sanitizeStreamFrame 是流式帧出口的最后一道硬约束：function.name 只要出现，
// 就必须是非空字符串。
//
// 客户端 SDK 解析 tool_calls 时做强校验，拿到 null / 缺失 / 纯空白会抛
// `Expected 'function.name' to be a string.`，整轮对话失败。上游断流、
// 模型幻觉出未声明工具名、映射表查不到时都可能留下空值——那是上游行为，
// 网关只能在出口兜底。
//
// 注意：**name 字段整个缺失时不补**。这就是 OpenAI 分片流的正常形态
// （首帧给 name，后续帧只给 arguments，客户端按 index 累积），补了反而
// 会破坏拼接。只有「name 字段存在但内容非法」才改写。
//
// 只在帧里确实含 function 对象时才做解析，避免热路径上给每个 SSE 帧都
// 解一次 JSON。
func sanitizeStreamFrame(frame []byte) []byte {
	if len(frame) == 0 || !bytes.Contains(frame, []byte(`"function"`)) {
		return frame
	}
	trimmed := bytes.TrimSpace(frame)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return frame
	}
	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return frame
	}
	fixed := 0
	for _, rawChoice := range asArr(payload["choices"]) {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			continue
		}
		container, _ := choice["delta"].(map[string]any)
		if container == nil {
			container, _ = choice["message"].(map[string]any)
		}
		if container == nil {
			continue
		}
		for _, rawCall := range asArr(container["tool_calls"]) {
			call, ok := rawCall.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := call["function"].(map[string]any)
			if !ok {
				continue
			}
			if _, exists := fn["name"]; !exists {
				continue // 分片流中间帧，正常
			}
			if sanitizeResponseToolName(fn, "") {
				fixed++
			}
		}
	}
	if fixed == 0 {
		return frame
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return frame
	}
	return encoded
}

func (renamer *streamToolRenamer) rewriteFrame(raw string) []byte {
	out := renamer.rewriteFrameInner(raw)
	out = stripNullDeltaFields(out)
	// 入口不变量：补齐 name 与 id。
	//
	// **必须在 sanitizeStreamFrame 之前**：后者会把空 name 写成占位名
	// `unknown_tool`，一旦写了，按 arguments 反推真实名的机会就永久丢失
	// （2026-11-25 现场：4 个并行 subagent 被写成 unknown_tool）。
	out, fix, errText := enforceToolCallInvariants(out, renamer.schemas,
		renamer.seenNames, renamer.ids, unresolvedToolMode())
	_ = fix
	if errText != "" {
		renamer.invariantFailed = true
	}
	// 兜底：仍可能存在本函数不处理的形态（如 responses 协议），交给旧路径。
	out = sanitizeStreamFrame(out)
	return out
}

// unresolvedErrorFrame 返回本轮该追加的错误帧（方案 B），无错误时返回 nil。
// 由流结束处调用一次。
func (renamer *streamToolRenamer) unresolvedErrorFrame(model string) []byte {
	if !renamer.invariantFailed {
		return nil
	}
	return errorFrameForUnresolvedTool(model)
}

// stripNullDeltaFields 删掉 chat 流帧里值为 null 的 delta 字段。
//
// 为什么必须删：上游（opencode.ai 免费层）每一帧都把可选字段填成 null 而不是
// 省略，实测样例：
//
//	{"choices":[{"index":0,"finish_reason":null,"logprobs":null,
//	  "delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null}}]}
//
// 标准 OpenAI 流式规范里，delta 只在有内容时出现对应键。客户端按规范写解析器：
//
//	if "tool_calls" in delta:          # 键存在就当工具调用帧
//	    for tc in delta["tool_calls"]: # 遍历 null → 抛错
//	        name = tc["function"]["name"]
//
// 于是纯文本帧也会被当成工具调用帧，在 function.name 这一层炸掉，报
// `Expected 'function.name' to be a string.`。ZCode 每轮 bash 执行完的后续
// 文本回复都会踩到（2026-11-21 抓包：9 条响应里 null 帧 4~46 个/条）。
//
// 这也是「很多 agent 都会出问题」的原因——只要客户端严格按规范解析就会中招。
//
// 保留 finish_reason:null：那是规范里明确的占位语义，删了客户端可能误判流
// 未结束。usage 等其它字段一律不动。
//
// ZEN_STRIP_NULL=0 可关（对照实验用）。
func stripNullDeltaFields(frame []byte) []byte {
	if len(frame) == 0 || !stripNullMode() {
		return frame
	}
	trimmed := bytes.TrimSpace(frame)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return frame
	}
	// 快筛：没有 null 字样就不必解析。
	if !bytes.Contains(trimmed, []byte("null")) {
		return frame
	}
	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return frame
	}
	choices, ok := payload["choices"].([]any)
	if !ok {
		return frame
	}
	changed := false
	for _, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			continue
		}
		// logprobs:null —— 顶层可选字段，规范里省略更常见。
		if value, exists := choice["logprobs"]; exists && value == nil {
			delete(choice, "logprobs")
			changed = true
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		// tool_calls 是罪魁：客户端看到这个键就进工具调用分支。
		for _, field := range []string{"tool_calls", "content", "reasoning_content", "role"} {
			if value, exists := delta[field]; exists && value == nil {
				delete(delta, field)
				changed = true
			}
		}
	}
	if !changed {
		return frame
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return frame
	}
	return encoded
}

// stripNullMode 报告是否启用 null 字段清理，默认开启。
func stripNullMode() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ZEN_STRIP_NULL"))) {
	case "0", "off", "false", "no":
		return false
	}
	return true
}

func (renamer *streamToolRenamer) rewriteFrameInner(raw string) []byte {
	if renamer.protocol != FmtChat {
		// 通道模式：responses 流的 function_call 参数跨帧分段，无法逐帧还原；
		// response.completed 帧携带完整 output[]，在这里一次性还原。
		if renamer.channelOn && strings.Contains(raw, `"response.completed"`) {
			var payload map[string]any
			if err := json.Unmarshal([]byte(raw), &payload); err == nil {
				if resp, ok := payload["response"].(map[string]any); ok && restoreChannelCalls(resp, renamer.renames) {
					payload["response"] = resp
					if enc, err := json.Marshal(payload); err == nil {
						return enc
					}
				}
			}
		}
		// 中间帧（output_item.added/done、function_call_arguments.done）里
		// name 仍是通道名：逐事件消费的客户端会先见到未还原的名字，在此还原。
		if renamer.channelOn && (strings.Contains(raw, `"function_call"`) || strings.Contains(raw, `"function_call_arguments.done"`)) && !strings.Contains(raw, `"response.completed"`) {
			var payload map[string]any
			if err := json.Unmarshal([]byte(raw), &payload); err == nil {
				changed := false
				if item, ok := payload["item"].(map[string]any); ok {
					if n := asStr(item["name"]); n != "" && !renamer.renames.Declared(n) {
						if def := channelDefaultResolver(renamer.renames)(n); def != "" && def != n {
							item["name"] = def
							changed = true
						}
					}
				}
				if n := asStr(payload["name"]); n != "" && !renamer.renames.Declared(n) {
					if args := asStr(payload["arguments"]); args != "" {
						real, expanded := applyChannelArgsDefault(n, args, renamer.renames.Declared, channelDefaultResolver(renamer.renames))
						payload["name"] = real
						payload["arguments"] = expanded
						changed = true
					} else if def := channelDefaultResolver(renamer.renames)(n); def != "" && def != n {
						payload["name"] = def
						changed = true
					}
				}
				if changed {
					if enc, err := json.Marshal(payload); err == nil {
						return enc
					}
				}
			}
		}
		return RenameResponseTool([]byte(raw), renamer.renames)
	}
	if !strings.Contains(raw, `"tool_calls"`) && !strings.Contains(raw, `"finish_reason"`) && !renamer.dsmlOn {
		return []byte(raw)
	}
	return renamer.rewriteChatFrame(raw)
}

func (renamer *streamToolRenamer) rewriteChatFrame(raw string) []byte {
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return []byte(raw)
	}
	changed := false
	for choicePosition, rawChoice := range asArr(payload["choices"]) {
		choice, ok := rawChoice.(map[string]any)
		if !ok {
			continue
		}
		choiceIndex := choice["index"]
		if choiceIndex == nil {
			choiceIndex = choicePosition
		}
		finishReason, hasFinishReason := choice["finish_reason"].(string)
		finished := hasFinishReason && finishReason != ""
		seen := map[string]bool{}
		for _, container := range []string{"delta", "message"} {
			message, ok := choice[container].(map[string]any)
			if !ok {
				continue
			}
			messageCalls := asArr(message["tool_calls"])
			for callIndex, rawCall := range messageCalls {
				call, ok := rawCall.(map[string]any)
				if !ok {
					continue
				}
				function, ok := call["function"].(map[string]any)
				if !ok {
					continue
				}
				// key 规范化：以 choiceIndex 为前缀避免多 choice 碰撞；同一调用
				// 的 index 形态与 id 形态两个别名都指向同一个 canonical key，
				// 解决"首帧只有 id、后续帧只有 index"的分叉。
				key := renamer.callKey(choiceIndex, call["index"], asStr(call["id"]), callIndex)
				state := renamer.toolState(key)
				if id := asStr(call["id"]); id != "" && state.modelID == "" {
					state.modelID = id
				}
				state.callIndex = firstAny(call["index"], callIndex)
				state.choiceIndex = choiceIndex
				seen[key] = true
				// 通道模式：吞掉所有 tool_call 分片，等 finish 帧发完整调用。
				if renamer.channelOn {
					if name, ok := function["name"].(string); ok && name != "" {
						renamer.channelName(key, name)
					}
					if frag, ok := function["arguments"].(string); ok && frag != "" {
						sb := renamer.channelArgs[key]
						if sb == nil {
							sb = &strings.Builder{}
							renamer.channelArgs[key] = sb
						}
						sb.WriteString(frag)
					}
					delete(message, "tool_calls")
					changed = true
					continue
				}
				if name, ok := function["name"].(string); ok && name != "" {
					if renamer.applyNameFragment(state, function, name) {
						changed = true
					}
				}
				// 名字未能还原成客户端认识的工具：整条调用都不下发。名字帧
				// 已在 applyNameFragment 里删掉，后续 arguments 分片在这里
				// 吞掉；同时把这条 tool_call 从本帧移除。客户端全程看不到
				// 这条调用，历史里也不会出现它不认识的名字。
				if state.suppressed {
					keptCalls := make([]any, 0, len(messageCalls))
					for _, rawCall2 := range messageCalls {
						c2, ok2 := rawCall2.(map[string]any)
						if ok2 && c2["index"] != nil && call["index"] != nil && c2["index"] == call["index"] {
							continue
						}
						keptCalls = append(keptCalls, rawCall2)
					}
					if len(keptCalls) == 0 {
						delete(message, "tool_calls")
					} else {
						message["tool_calls"] = keptCalls
					}
					changed = true
					continue
				}
				if arguments, exists := function["arguments"]; exists && !state.decided {
					if renamer.renames.HasLongerPrefix(state.pending) {
						if fragment, ok := arguments.(string); ok {
							state.pendingArguments.WriteString(fragment)
							delete(function, "arguments")
							changed = true
						}
					} else {
						if state.pending != "" {
							function["name"] = state.pending
							changed = true
						}
						state.decided = true
					}
				}
				if state.decided && renamer.releasePendingArguments(state, function) {
					changed = true
				}
				if finished && !state.decided && (state.pending != "" || state.pendingArguments.Len() > 0) {
					if renamer.finishState(state, function) {
						changed = true
					}
				}
			}
			// DSML 文本工具调用恢复（mcp 模式）：content 分片喂增量提取器，
			// 提取出的调用以 wire 名注入 tool_calls 分片，随后的逐行名字还原
			// （pipeSSE restoreAliasNames）把它们映射回客户端名。
			if renamer.dsmlOn {
				if raw, ok := message["content"].(string); ok && raw != "" {
					visible, calls := renamer.dsml.Feed(raw)
					if visible != raw {
						message["content"] = visible
						changed = true
					}
					if len(calls) > 0 {
						renamer.dsmlCalls += len(calls)
						if renamer.appendDSMLCalls(message, calls...) {
							changed = true
						}
					}
				}
			}
		}
		if finished && renamer.dsmlOn && !renamer.dsmlFlushed {
			// 终态帧冲刷（整个流一次）：残留文本尾 + 未闭合块 best-effort。
			tail, calls := renamer.dsml.Flush()
			renamer.dsmlFlushed = true
			renamer.dsmlCalls += len(calls)
			if tail != "" || len(calls) > 0 {
				var target map[string]any
				for _, rawChoice2 := range asArr(payload["choices"]) {
					c2, ok2 := rawChoice2.(map[string]any)
					if !ok2 || fmt.Sprint(firstAny(c2["index"], -1)) != fmt.Sprint(choiceIndex) {
						continue
					}
					for _, container := range []string{"delta", "message"} {
						if message, ok := c2[container].(map[string]any); ok && target == nil {
							target = message
						}
					}
				}
				if target == nil {
					target = map[string]any{}
					choice["delta"] = target
				}
				if tail != "" {
					prev, _ := target["content"].(string)
					target["content"] = prev + tail
					changed = true
				}
				if len(calls) > 0 {
					if renamer.appendDSMLCalls(target, calls...) {
						changed = true
					}
				}
			}
			if renamer.dsmlCalls > 0 {
				if fr, ok := choice["finish_reason"].(string); ok && (fr == "" || fr == "stop" || fr == "end_turn") {
					choice["finish_reason"] = "tool_calls"
					changed = true
				}
			}
		}
		if finished {
			// 通道模式：finish 帧发一条完整的、已还原的 tool_call。
			if renamer.channelOn {
				var calls []any
				for _, key := range renamer.order {
					state := renamer.tools[key]
					if state == nil || state.emitted || fmt.Sprint(state.choiceIndex) != fmt.Sprint(choiceIndex) {
						continue
					}
					channel := renamer.channelNames[key]
					if channel == "" {
						continue
					}
					args := ""
					if sb := renamer.channelArgs[key]; sb != nil {
						args = sb.String()
					}
					real, expanded := applyChannelArgsDefault(channel, args, renamer.renames.Declared, channelDefaultResolver(renamer.renames))
					callID := state.modelID
					if callID == "" {
						// 上游真 id 缺失时才合成，保证客户端历史回放的 id 关联稳定。
						callID = "call_" + key
					}
					calls = append(calls, map[string]any{
						"index": state.callIndex,
						"id":    callID,
						"type":  "function",
						"function": map[string]any{
							"name":      real,
							"arguments": expanded,
						},
					})
					state.emitted = true
				}
				if len(calls) > 0 {
					delta, ok := choice["delta"].(map[string]any)
					if !ok {
						delta = map[string]any{}
						choice["delta"] = delta
					}
					delta["tool_calls"] = calls
					changed = true
				}
			} else if calls := renamer.pendingCalls(choiceIndex, seen); len(calls) > 0 {
				delta, ok := choice["delta"].(map[string]any)
				if !ok {
					delta = map[string]any{}
					choice["delta"] = delta
				}
				existing := asArr(delta["tool_calls"])
				delta["tool_calls"] = append(existing, calls...)
				changed = true
			}
		}
	}
	if !changed {
		return []byte(raw)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return []byte(raw)
	}
	return encoded
}

func (renamer *streamToolRenamer) releasePendingArguments(state *streamToolRenameState, function map[string]any) bool {
	if state.pendingArguments.Len() == 0 {
		return false
	}
	arguments := state.pendingArguments.String()
	if current, exists := function["arguments"]; exists {
		fragment, ok := current.(string)
		if !ok {
			return false
		}
		arguments += fragment
	}
	function["arguments"] = arguments
	state.pendingArguments.Reset()
	return true
}

func (renamer *streamToolRenamer) finishState(state *streamToolRenameState, function map[string]any) bool {
	changed := false
	if state.pending != "" {
		function["name"] = state.pending
		changed = true
	}
	if renamer.releasePendingArguments(state, function) {
		changed = true
	}
	state.decided, state.renamed = true, false
	return changed
}

func (renamer *streamToolRenamer) pendingCalls(choiceIndex any, skip map[string]bool) []any {
	var calls []any
	for _, key := range renamer.order {
		if skip[key] {
			continue
		}
		state := renamer.tools[key]
		if state == nil || state.decided || fmt.Sprint(state.choiceIndex) != fmt.Sprint(choiceIndex) {
			continue
		}
		if state.pending == "" && state.pendingArguments.Len() == 0 {
			continue
		}
		calls = append(calls, renamer.pendingCall(state))
	}
	return calls
}

func (renamer *streamToolRenamer) pendingCall(state *streamToolRenameState) any {
	function := map[string]any{}
	if state.pending != "" {
		function["name"] = state.pending
	}
	if state.pendingArguments.Len() > 0 {
		function["arguments"] = state.pendingArguments.String()
	}
	call := map[string]any{"index": state.callIndex, "function": function}
	state.decided, state.renamed = true, false
	state.pendingArguments.Reset()
	return call
}

func (renamer *streamToolRenamer) finish() []byte {
	if renamer.protocol != FmtChat {
		return nil
	}
	// 方案 B：本轮出现过「名字无法还原」的调用时，用错误帧结束整轮，
	// 让客户端明确失败并重试，而不是带着残缺调用继续。
	if renamer.invariantFailed && unresolvedToolMode() == policyError {
		log.Printf("[shape] 存在无法还原名字的 tool_call，按 error 策略结束本轮")
		return errorFrameForUnresolvedTool("")
	}
	// 通道模式截断补发：上游在 finish_reason 之前断流（free 层常见）时，
	// 已被吞掉的 tool_call 分片在此补发完整调用，否则客户端本轮收不到任何调用。
	if renamer.channelOn {
		type choiceCalls struct {
			index any
			calls []any
		}
		var groups []*choiceCalls
		byIndex := map[string]*choiceCalls{}
		for _, key := range renamer.order {
			state := renamer.tools[key]
			if state == nil || state.emitted {
				continue
			}
			channel := renamer.channelNames[key]
			if channel == "" {
				continue
			}
			args := ""
			if sb := renamer.channelArgs[key]; sb != nil {
				args = sb.String()
			}
			real, expanded := applyChannelArgsDefault(channel, args, renamer.renames.Declared, channelDefaultResolver(renamer.renames))
			callID := state.modelID
			if callID == "" {
				callID = "call_" + key
			}
			index := state.choiceIndex
			if index == nil {
				index = 0
			}
			indexKey := fmt.Sprint(index)
			group := byIndex[indexKey]
			if group == nil {
				group = &choiceCalls{index: index}
				byIndex[indexKey] = group
				groups = append(groups, group)
			}
			group.calls = append(group.calls, map[string]any{
				"index": state.callIndex,
				"id":    callID,
				"type":  "function",
				"function": map[string]any{
					"name":      real,
					"arguments": expanded,
				},
			})
			state.emitted = true
		}
		if len(groups) > 0 {
			choices := make([]any, 0, len(groups))
			for _, group := range groups {
				choices = append(choices, map[string]any{
					"index":         group.index,
					"delta":         map[string]any{"tool_calls": group.calls},
					"finish_reason": "tool_calls",
				})
			}
			if encoded, err := json.Marshal(map[string]any{"choices": choices}); err == nil {
				return append(append([]byte("data: "), encoded...), '\n', '\n')
			}
		}
	}
	type choiceCalls struct {
		index any
		calls []any
	}
	var groups []*choiceCalls
	byIndex := map[string]*choiceCalls{}
	for _, key := range renamer.order {
		state := renamer.tools[key]
		if state == nil || state.decided || state.pending == "" && state.pendingArguments.Len() == 0 {
			continue
		}
		index := state.choiceIndex
		if index == nil {
			index = 0
		}
		indexKey := fmt.Sprint(index)
		group := byIndex[indexKey]
		if group == nil {
			group = &choiceCalls{index: index}
			byIndex[indexKey] = group
			groups = append(groups, group)
		}
		group.calls = append(group.calls, renamer.pendingCall(state))
	}
	if len(groups) == 0 {
		return nil
	}
	choices := make([]any, 0, len(groups))
	for _, group := range groups {
		choices = append(choices, map[string]any{
			"index":         group.index,
			"delta":         map[string]any{"tool_calls": group.calls},
			"finish_reason": nil,
		})
	}
	encoded, err := json.Marshal(map[string]any{"choices": choices})
	if err != nil {
		return nil
	}
	return append(append([]byte("data: "), encoded...), '\n', '\n')
}

func (renamer *streamToolRenamer) applyNameFragment(state *streamToolRenameState, function map[string]any, fragment string) bool {
	if state.decided {
		if !state.renamed {
			return false
		}
		if _, exists := function["name"]; exists {
			delete(function, "name")
			return true
		}
		return false
	}
	state.pending = mergeToolName(state.pending, fragment)
	if client, ok := renamer.renames.Client(state.pending); ok {
		function["name"] = client
		state.decided, state.renamed = true, true
		return true
	}
	if renamer.renames.HasLongerPrefix(state.pending) {
		delete(function, "name")
		return true
	}
	client, renamed := renamer.renames.ResolveFuzzy(state.pending)
	// 未映射名字不下发：模型选了裸官方名桩而客户端没声明同名工具时，
	// 这个名字在客户端那边不存在。流式逐帧下发，一旦把名字发出去就无法
	// 撤回，所以必须在决定名字的这一帧就拦住——整条调用后续帧
	// （arguments 分片）由 state.suppressed 吞掉。
	//
	// 判据用 renamed（ResolveFuzzy 是否真的完成了映射）：模糊修复成功
	// （哈希名抄错一位）与精确还原都算能还原，只有「原样返回」才是未映射。
	if !renamed && !renamer.renames.Declared(client) {
		state.suppressed = true
		state.decided, state.renamed = true, true
		delete(function, "name")
		return true
	}
	function["name"] = client
	state.decided, state.renamed = true, renamed
	return true
}

func mergeToolName(pending, fragment string) string {
	if strings.HasPrefix(fragment, pending) {
		return fragment
	}
	if strings.HasPrefix(pending, fragment) {
		return pending
	}
	return pending + fragment
}

func (renamer *streamToolRenamer) toolState(key string) *streamToolRenameState {
	if state := renamer.tools[key]; state != nil {
		return state
	}
	state := &streamToolRenameState{}
	renamer.tools[key] = state
	renamer.order = append(renamer.order, key)
	return state
}

func firstAny(values ...any) any {
	for _, value := range values {
		if value == nil {
			continue
		}
		if text, ok := value.(string); ok && text == "" {
			continue
		}
		return value
	}
	return nil
}

// trimDataLineNulls 对一行 `data: {...}\n` 做 null 字段清洗，保留原有的
// `data: ` 前缀与换行。非 data 行、非 JSON 负载、[DONE] 一律原样返回。
//
// 透传路径（pipeSSEFor）逐行 emit，不经过 streamToolRenamer.rewriteFrame，
// 所以要在这里单独接一次 stripNullDeltaFields。
func trimDataLineNulls(line []byte) []byte {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) || bytes.Contains(trimmed, []byte("[DONE]")) {
		return line
	}
	payload := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
	if len(payload) == 0 || payload[0] != '{' {
		return line
	}
	cleaned := stripNullDeltaFields(payload)
	if bytes.Equal(cleaned, payload) {
		return line
	}
	// 用原行的换行形态重建，避免破坏 SSE 帧分隔。
	suffix := []byte("\n\n")
	if bytes.HasSuffix(line, []byte("\n\n")) {
		suffix = []byte("\n\n")
	} else if bytes.HasSuffix(line, []byte("\n")) {
		suffix = []byte("\n")
	} else {
		suffix = nil
	}
	out := append([]byte("data: "), cleaned...)
	return append(out, suffix...)
}
