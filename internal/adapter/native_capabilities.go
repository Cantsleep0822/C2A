package adapter

import "github.com/gin-gonic/gin"

func NativeCapabilities(c *gin.Context) {
	c.JSON(200, gin.H{
		"protocol":           "native-web",
		"upstream_verified":  false,
		"system_transport":   "personalized_styles plus explicit first-turn request instructions; no synthetic context.txt; web instructions are not the official API system role",
		"web_internal_tools": "Known web sandbox and tool_search calls stay upstream and are excluded from public API content; registered client tools retain their original names and call IDs. Search results never authorize unregistered executors.",
		"tool_updates": gin.H{
			"web_display_events":     "tool_use_block_update_delta is diagnostic metadata only; new fields never change executable identity/input. Late tool display and thinking summary events do not reopen completed API blocks.",
			"client_call_delivery":   "Client tool calls are emitted only after complete JSON object validation, in UTF-8 chunks up to 16 KiB; schemas and original call IDs remain native. Text continues streaming normally.",
			"during_tool_results":    "Additions, reordering and description/cache/streaming-hint changes are accepted without interrupting result submission. New definitions take effect at the next completion boundary; active schemas and executors remain fixed.",
			"at_completion_boundary": "Tools may be replaced or cleared with an explicit empty array. Omitted tools inherit the saved configuration.",
			"conflicts":              "Changing/removing active schemas or executors returns 409 with x-should-retry:false; session_busy remains retryable.",
		},
		"session_lifetime": gin.H{"api_turn_timeout_seconds": 1200, "idle_expiry_seconds": 300, "persistence": "Live completion streams survive tool yields but cannot survive process restarts or upstream tool-result deadlines.", "abandonment": "Failure, cancellation, expiry and graceful shutdown attempt a bounded stop_response scoped to the original completion_request_id; a stop can still fail upstream."},
		"thinking": gin.H{
			"mode": "adaptive", "default_effort": "high",
			"accepted_effort_levels": []string{"low", "medium", "high", "xhigh", "max"},
			"anthropic_parameter":    "output_config.effort", "chat_parameter": "reasoning_effort", "responses_parameter": "reasoning.effort",
			"forwarding":        "Exact effort value is sent to Claude.ai; upstream model/account acceptance is not verified. No max-to-xhigh downgrade.",
			"change_boundary":   "A new completion/user turn; an already open tool-result stream retains its original effort.",
			"web_summary_delta": "thinking_summary_delta is accepted as web display metadata; it is never inserted into answer text.",
			"anthropic_output":  "Only upstream-signed thinking and nonempty redacted data are emitted. Signed thinking is buffered until block completion; signatures are never synthesized.",
			"openai_output":     "Public reasoning text is available in Chat reasoning_content and Responses reasoning summary items.",
		},
		"server_tools":   []string{"web_search_*", "web_fetch_*", "code_execution_*", "tool_search_tool_regex*", "tool_search_tool_bm25*"},
		"client_tools":   []string{"function", "bash_*", "text_editor_*", "computer_*"},
		"openai_aliases": gin.H{"web_search": "web_search_20250305", "code_interpreter": "code_execution_20250825"},
		"bridges":        gin.H{"mcp": "gateway executes remote Streamable HTTP MCP tools", "free_text": "single string JSON argument; no grammar enforcement", "tool_result_context": "Accompanying user text is appended as a labelled block to the last upstream tool result; IDs, original result blocks and is_error are preserved"},
		"unsupported":    []string{"grammar constrained decoding", "OpenAI vector stores/file_search", "OpenAI file/container IDs", "MCP interactive approval", "MCP legacy SSE transport", "tool_choice other than auto", "strict schema guarantee", "structured JSON output formats", "purchased API balance endpoints"},
		"note":           "Server descriptors are forwarded to Claude.ai. Availability and accepted tool versions depend on the account and web backend. The gateway does not create paid API permissions.",
	})
}
