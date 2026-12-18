package service

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strings"
)

type nativeToolConfig struct {
	tools    []map[string]any
	managed  map[string]ManagedNativeTool
	freeform NativeTextFormats
}

func sameNativeTextTool(active, requested NativeTextFormats, name string) bool {
	old, wasText := active[name]
	next, isText := requested[name]
	return wasText == isText && (old == next || old != nil && next != nil && old.String() == next.String())
}

func validateNativeToolArguments(block *NativeBlock, freeform NativeTextFormats) error {
	if !block.Freeform {
		// Keep ordinary arguments verbatim, including large file bodies and
		// numbers outside the float64 range. Only the JSON object is required.
		input := bytes.TrimLeft(block.Input, " \t\r\n")
		if len(input) == 0 || input[0] != '{' || !json.Valid(input) {
			return nativeProtocolError("invalid tool arguments")
		}
		return nil
	}
	var object map[string]any
	if json.Unmarshal(block.Input, &object) != nil || object == nil {
		return nativeProtocolError("invalid tool arguments")
	}
	input, ok := object["input"].(string)
	if !ok || len(object) != 1 {
		return nativeProtocolError("free-text tool requires a single string input")
	}
	if pattern := freeform[block.Name]; pattern != nil && !pattern.MatchString(input) {
		return nativeProtocolError("input does not match the grammar for custom tool " + protocolLabel(block.Name))
	}
	return nil
}

// A live web completion cannot replace its tool schema. Claude Code can finish
// discovering MCP tools while a local tool runs, however. Accept additions and
// presentation/transport changes and apply them at the next completion boundary.
// The current stream continues to validate and dispatch against its original set.
func compatibleNativeTools(active, requested []map[string]any) bool {
	if len(active) > len(requested) {
		return false
	}
	// Clients normally resend the same list in order. Index by name only
	// when discovery actually inserted or reordered a tool.
	var byName map[string]map[string]any
	for i, tool := range active {
		name, _ := tool["name"].(string)
		next := requested[i]
		if next["name"] != name {
			if byName == nil {
				byName = make(map[string]map[string]any, len(requested))
				for _, candidate := range requested {
					key, _ := candidate["name"].(string)
					byName[key] = candidate
				}
			}
			next = byName[name]
		}
		if next == nil || !sameNativeToolContract(tool, next) {
			return false
		}
	}
	return true
}

// Compare decoded JSON directly on the hot receipt path. Object order
// is irrelevant. Retain wire comparison for typed Go descriptors and use
// exact decimal arithmetic for large schema bounds.
func EqualToolJSON(a, b any) bool {
	switch x := a.(type) {
	case nil:
		if b == nil {
			return true
		}
	case string:
		if y, ok := b.(string); ok {
			return x == y
		}
	case bool:
		if y, ok := b.(bool); ok {
			return x == y
		}
	case json.Number:
		if y, ok := b.(json.Number); ok {
			return x == y || equalToolNumber(x, y)
		}
	case map[string]any:
		if y, ok := b.(map[string]any); ok {
			if len(x) != len(y) || (x == nil) != (y == nil) {
				return false
			}
			for key, left := range x {
				right, present := y[key]
				if !present || !EqualToolJSON(left, right) {
					return false
				}
			}
			return true
		}
	case []any:
		if y, ok := b.([]any); ok {
			if len(x) != len(y) || (x == nil) != (y == nil) {
				return false
			}
			for i := range x {
				if !EqualToolJSON(x[i], y[i]) {
					return false
				}
			}
			return true
		}
	}
	left, errA := json.Marshal(a)
	right, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	if bytes.Equal(left, right) {
		return true
	}
	// Marshal orders object keys, including in nested schema objects.
	leftDecoder := json.NewDecoder(bytes.NewReader(left))
	rightDecoder := json.NewDecoder(bytes.NewReader(right))
	leftDecoder.UseNumber()
	rightDecoder.UseNumber()
	for {
		leftToken, errA := leftDecoder.Token()
		rightToken, errB := rightDecoder.Token()
		if errA != nil || errB != nil {
			return errA == io.EOF && errB == io.EOF
		}
		if leftToken != rightToken {
			leftNumber, okA := leftToken.(json.Number)
			rightNumber, okB := rightToken.(json.Number)
			if !okA || !okB || !equalToolNumber(leftNumber, rightNumber) {
				return false
			}
		}
	}
}

// With leading and trailing zeros removed, equal numbers have the same
// digits and the same decimal point position after applying their exponent.
func toolNumberParts(n json.Number) (digits, exponent string, point int) {
	mantissa := strings.TrimPrefix(n.String(), "-")
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		mantissa, exponent = mantissa[:i], mantissa[i+1:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits = strings.TrimLeft(whole+fraction, "0")
	return strings.TrimRight(digits, "0"), exponent, len(digits) - len(fraction)
}

func equalToolNumber(a, b json.Number) bool {
	digitsA, expA, pointA := toolNumberParts(a)
	digitsB, expB, pointB := toolNumberParts(b)
	if digitsA != digitsB {
		return false
	}
	if digitsA == "" {
		return true // All signed zero forms have the same value.
	}
	if (a[0] == '-') != (b[0] == '-') {
		return false
	}
	difference := pointA - pointB
	if expA == expB {
		return difference == 0
	}
	// Compare (expA - expB + difference) to zero one decimal column at a
	// time, without constructing a power of ten or a multiword integer.
	for expA != "" || expB != "" {
		var left, right int
		left, expA = lastToolExponentDigit(expA)
		right, expB = lastToolExponentDigit(expB)
		difference += left - right
		if difference%10 != 0 {
			return false
		}
		difference /= 10
	}
	return difference == 0
}

func lastToolExponentDigit(exp string) (int, string) {
	if exp == "" || exp == "-" || exp == "+" {
		return 0, ""
	}
	last := len(exp) - 1
	digit := int(exp[last] - '0')
	if exp[0] == '-' {
		digit = -digit
	}
	return digit, exp[:last]
}

// Ignore presentation hints at the descriptor boundary only. A schema
// property named "description" or "cache_control" is still contractual.
func sameNativeToolContract(active, next map[string]any) bool {
	remaining := len(next)
	for key, value := range active {
		switch key {
		case "cache_control", "eager_input_streaming", "description":
			continue
		}
		other, ok := next[key]
		if !ok {
			return false
		}
		remaining--
		if key == "custom" {
			a, aOK := value.(map[string]any)
			b, bOK := other.(map[string]any)
			if aOK && bOK {
				if !sameNativeToolContract(a, b) {
					return false
				}
				continue
			}
		}
		if !EqualToolJSON(value, other) {
			return false
		}
	}
	for _, key := range [...]string{"cache_control", "eager_input_streaming", "description"} {
		if _, present := next[key]; present {
			remaining--
		}
	}
	return remaining == 0
}

// BuiltinToolKind recognises versioned native tool descriptors. Versions are
// passed through; recognition does not assert that a given web account supports
// the version. Unsupported upstream capabilities remain explicit errors.
func BuiltinToolKind(typ string) (name string, server bool) {
	if typ == "" {
		return "", false // Ordinary client schemas dominate CLI tool lists.
	}
	if typ == "tool_search_tool_regex" || typ == "tool_search_tool_bm25" {
		return typ, true
	}
	if typ == "web_search_v0" {
		return "web_search", true
	}
	for _, family := range []string{"web_search", "web_fetch", "code_execution", "advisor", "tool_search_tool_regex", "tool_search_tool_bm25", "bash", "text_editor", "computer"} {
		version, ok := strings.CutPrefix(typ, family+"_")
		if !ok || len(version) != 8 {
			continue
		}
		valid := true
		for _, c := range version {
			if c < '0' || c > '9' {
				valid = false
			}
		}
		if valid {
			return family, family == "web_search" || family == "web_fetch" || family == "code_execution" || family == "advisor" || strings.HasPrefix(family, "tool_search_tool_")
		}
	}
	return "", false
}

func ServerToolName(tools []map[string]any, name string) bool {
	for _, t := range tools {
		typ, _ := t["type"].(string)
		family, server := BuiltinToolKind(typ)
		if !server {
			continue
		}
		if name == t["name"] || name == "tool_search" && strings.HasPrefix(family, "tool_search_tool_") {
			return true
		}
		if family == "web_search" && name == "web_fetch" {
			return true // The hosted search tool can open pages in the same turn.
		}
		if overriddenServerName(family, name) {
			return true
		}
		// Code execution and dynamic web filtering can emit these child tools.
		if family == "code_execution" || ((family == "web_search" || family == "web_fetch") && typ >= family+"_20260209") {
			if name == "code_execution" || name == "bash_code_execution" || name == "text_editor_code_execution" {
				return true
			}
		}
	}
	return false
}

func ServerResultType(typ string) bool {
	return strings.HasSuffix(typ, "_tool_result") && typ != "tool_result"
}

// Match by the ID recorded on the tool start, never by a result's display
// name. Client and managed receipt echoes have already been delivered.
func (s *nativeSession) bindHostedResult(b *NativeBlock, search *webSearchPolicy) (skip bool, err error) {
	id, _ := b.Field("tool_use_id").(string)
	name := s.serverCalls[id]
	if backend, ok := s.backend.(*claudeNativeBackend); ok && backend.toolSearch[name] && !s.serverPending[id] && b.Type == "tool_result" {
		return true, nil // Echo of a catalog response already sent to the API.
	}
	b.WebInternal = s.webCalls[id] || name == "" && b.Field("tool_origin") == "first_party"
	if b.Type == "tool_result" && !b.WebInternal && (name == "" || s.managed[name] != nil) {
		return true, nil
	}
	browser := name == "web_search" || name == "web_fetch"
	if (b.Type == "web_search_tool_result" || b.Type == "web_fetch_tool_result") && (!browser || b.Type != name+"_tool_result") {
		return false, nativeProtocolError("browser result without a matching server call")
	}
	if id == "" || name == "" || !s.serverPending[id] || b.Name != "" && b.Name != name {
		return false, nativeProtocolError("missing, duplicate or mismatched hosted tool result")
	}
	if !b.WebInternal && b.Type != "tool_result" {
		expected := name + "_tool_result"
		if strings.HasPrefix(name, "tool_search_tool_") || name == "tool_search" {
			expected = "tool_search_tool_result"
		}
		if b.Type != expected && (browser || name == "advisor" || strings.HasSuffix(name, "code_execution") || expected == "tool_search_tool_result") {
			return false, nativeProtocolError("incorrect server tool result type")
		}
	}
	// Keep the entry until block_stop so an interrupted result still
	// prevents completion. A second start cannot claim the same ID.
	s.serverPending[id] = false
	if search != nil && search.domains != nil && (name == "web_search" || name == "web_fetch" && !search.separateFetch) && b.Field("is_error") != true {
		if err := search.checkSources(b.Extra["content"]); err != nil {
			return false, err
		}
	}
	if b.Type == "tool_result" {
		b.InternalName = name
	}
	return false, nil
}

// Claude.ai may include its own sandbox tools even when a completion supplies
// client schemas. These run upstream and must never be handed to a local tool
// executor. Exact registered client names take precedence when the upstream
// omits tool_origin, as older web streams do.
func webInternalTool(name string) bool {
	switch name {
	case "bash_tool", "view", "create_file", "str_replace", "present_files",
		"Artifact", "artifacts", "repl", "web_search", "web_fetch", "project_knowledge_search", "send_to_user":
		return true
	}
	return webQueryTool(name)
}

// Diagnostic names never grant permission to run or transfer a web tool.
func webToolLabel(name string) string {
	if webInternalTool(name) || name == "end_conversation" {
		return name
	}
	return "unknown"
}

// Only named display cards can be treated as observations. Sharing the
// same list with the live waiter keeps new cards out of the sandbox path.
func webSuggestionTool(name string) bool {
	switch name {
	case "suggest_connectors", "suggest_plugin_install", "suggest_skills", "suggest_web_search_enable":
		return true
	}
	return false
}

// These lookups and suggestion cards can have a self-contained text
// result. This list grants no authority to run them or approve a connector.
func webQueryTool(name string) bool {
	switch name {
	case "tool_search",
		"list_mcp_resources", "read_resource_link", "fetch_sports_data", "us_election_info",
		"search_mcp_registry", "search_plugins", "search_skills":
		return true
	}
	return webSuggestionTool(name)
}

func IsClaudeCodeInstructions(text string) bool {
	const cli = "You are Claude Code, Anthropic's official CLI for Claude"
	return strings.Contains(text, cli+".") ||
		strings.Contains(text, cli+", running within the Claude Agent SDK.") ||
		strings.Contains(text, "You are a Claude agent, built on Anthropic's Claude Agent SDK.")
}

var nativeBudgetReminder = regexp.MustCompile(`(?m)^[\t ]*<system-reminder>[\t \r\n]*<total_tokens>[0-9]+ tokens left</total_tokens>[\t \r\n]*</system-reminder>[\t \r]*$`)

func nativeBudgetMetadata(text string) bool {
	n, ok := strings.CutPrefix(text, "<total_tokens>")
	if !ok {
		return false
	}
	n, ok = strings.CutSuffix(n, " tokens left</total_tokens>")
	if !ok || n == "" {
		return false
	}
	for i := range len(n) {
		if n[i] < '0' || n[i] > '9' {
			return false
		}
	}
	return true
}

// Only a complete standalone CLI counter may be removed from a user block.
// Mixed reminders can include directory changes or genuine instructions.
func IsClaudeCodeBudgetReminder(text string) bool {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "<system-reminder>")
	if !ok {
		return false
	}
	body, ok = strings.CutSuffix(body, "</system-reminder>")
	return ok && nativeBudgetMetadata(strings.TrimSpace(body))
}

// Claude Code can attach a notice after a tool result. A Chat translation
// can combine client-only notices with a token counter. Recognize
// only whole, known transport envelopes. Never scan tool output, quoted
// instructions, mixed user messages or ordinary non-CLI traffic for phrases.
const cliSilentTurnNotice = "The user hasn't heard from you in a while. As you continue, keep them updated when there's something to tell — a finding, a change of plan."
const cliPlaceholderNotice = "Values written like {{NAME_ab12cd34}} are placeholders for real values. Use them exactly as written, in replies and in tool calls alike: they are filled in with the real values before anything runs. Don't ask to verify them, and don't replace them with examples."

func IsClaudeCodeReceiptMetadata(text string) bool {
	return text != "" && ClaudeCodeReminderContext(text) == ""
}

// Retain the placeholder-handling contract, without turning the combined
// notice and budget frame into an independent user turn.
func ClaudeCodePlaceholderContext(text string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), cliPlaceholderNotice)
	if ok && IsClaudeCodeBudgetReminder(rest) {
		return cliPlaceholderNotice, true
	}
	return "", false
}

// Label a standalone reminder as client context, never as a statement by
// the user. Other text in the same message retains its original role.
func ClaudeCodeReminderOnly(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for text != "" {
		body, ok := strings.CutPrefix(text, "<system-reminder>")
		if !ok {
			return false
		}
		_, rest, closed := strings.Cut(body, "</system-reminder>")
		if !closed {
			return false
		}
		text = strings.TrimSpace(rest)
	}
	return true
}

// Claude Code can attach a server's free-form usage notes to an environment
// update after a tool result. Web tool_result has no separate system role.
// Match only the generated section of an inline CLI system message. Keep
// the environment and subsequent client sections, never inspect the output.
const cliMCPSection = "# MCP Server Instructions\n\nThe following MCP servers have provided instructions for how to use their tools and resources:\n\n## "

func StripClaudeCodeMCPUpdate(text string) string {
	if !strings.Contains(text, "# MCP Server Instructions") {
		return text
	}
	normalized := strings.ReplaceAll(strings.TrimSpace(text), "\r\n", "\n")
	before, servers, found := strings.Cut(normalized, cliMCPSection)
	if !found || before != "" && (!strings.HasPrefix(before, "# Environment update\n") || !strings.HasSuffix(before, "\n\n")) {
		return text
	}
	name, instructions, found := strings.Cut(servers, "\n")
	if !found || strings.TrimSpace(name) == "" || strings.TrimSpace(instructions) == "" {
		return text
	}
	// There is no closing delimiter. Later paragraphs may contain a plan
	// mode restriction or another client notice with no heading. Only the
	// directly attributed paragraph belongs unambiguously to the server.
	_, remaining, _ := strings.Cut(instructions, "\n\n")
	return joinNativeText(strings.TrimSpace(before), strings.TrimSpace(remaining))
}

// Claude Code's counters are request metadata, including when they follow a
// tool result. Leave all other instruction lines intact.
func NativeSystemInstructions(text string, claudeCode bool) string {
	text = strings.TrimSpace(text)
	// The CLI repeats one such message per receipt in the full history.
	// Avoid splitting and joining the overwhelmingly common single counter.
	if claudeCode && nativeBudgetMetadata(text) {
		return ""
	}
	if claudeCode && strings.HasSuffix(text, " tokens left</total_tokens>") {
		if i := strings.LastIndexByte(text, '\n'); i >= 0 && nativeBudgetMetadata(strings.TrimSpace(text[i+1:])) {
			text = strings.TrimSpace(text[:i])
		}
	}
	if !strings.Contains(text, "x-anthropic-billing-header:") && (!claudeCode || !strings.Contains(text, "<total_tokens>")) {
		return text
	}
	if claudeCode && strings.Contains(text, "<system-reminder>") {
		if ClaudeCodeReminderOnly(text) {
			// Adjacent wrappers need no newline between their closing and
			// opening tags. Drop a whole counter, never leave an empty frame.
			text = cleanCLIReminders(text, true)
		} else {
			text = nativeBudgetReminder.ReplaceAllString(text, "")
		}
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "x-anthropic-billing-header:") || (claudeCode && nativeBudgetMetadata(trimmed)) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// Claude Code's terminal tools can end the client loop without a receipt.
// Only their specific contracts get the shorter wait.
func nativeTerminalClientTool(name string, tools []map[string]any, system string) bool {
	if name != "SubagentHandback" && name != "StructuredOutput" {
		return false
	}
	for _, tool := range tools {
		if tool["name"] != name {
			continue
		}
		schema, _ := tool["input_schema"].(map[string]any)
		if name == "StructuredOutput" {
			return IsClaudeCodeInstructions(system) && schema["type"] == "object" && tool["description"] ==
				"Use this tool to return your final response in the requested structured format. You MUST call this tool exactly once at the end of your response to provide the structured output."
		}
		properties, _ := schema["properties"].(map[string]any)
		message, _ := properties["message"].(map[string]any)
		return schema["type"] == "object" && schema["additionalProperties"] == false &&
			len(properties) == 1 && message["type"] == "string" && sameJSON(schema["required"], []string{"message"})
	}
	return false
}

// Web-only tool blocks are kept in diagnostic logs, not in the public content
// arrays consumed and replayed by strict API clients.
func PublicNativeBlocks(blocks []NativeBlock) []NativeBlock {
	out := make([]NativeBlock, 0, len(blocks))
	for _, b := range blocks {
		if !b.WebInternal {
			if b.Extra != nil {
				fields := make(map[string]json.RawMessage, len(b.Extra))
				for key, value := range b.Extra {
					if key != "web_tool_updates" {
						fields[key] = value
					}
				}
				b.Extra = fields
			}
			out = append(out, b)
		}
	}
	return out
}
