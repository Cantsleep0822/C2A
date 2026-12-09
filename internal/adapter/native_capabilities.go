package adapter

import "github.com/gin-gonic/gin"

func NativeCapabilities(c *gin.Context) {
	c.JSON(200, gin.H{
		"protocol":          "native-web",
		"upstream_verified": false,
		"quota_continuation": gin.H{
			"mode":         "experimental_server_native_fork",
			"trigger":      "An explicit quota rejection before generation can switch to an eligible account in the same pool. Existing chats require a completed checkpoint or a verified pending-tool fork with a receipt that was rejected or has not been submitted.",
			"verification": "The target uses its own credentials and must confirm the mutation and match the full source branch. The previous checkpoint remains available until a completed-branch candidate delivers a verified first turn. A pending-tool fork requires confirmation of the exact receipt and usable new output before binding.",
			"limits":       "Cross-account authorization and pending-state copying are not verified on live accounts. A pending fork requires matching full history plus a real unconsumed elicitation, exact tool ID/arguments and model, on both accounts. Accepted receipts, terminated turns, upgraded conversations, containers and unverifiable attachment remaps are not migrated. Hidden reasoning and server cache preservation cannot be proved from exported data.",
			"fallback":     "No textual transcript, summary, context attachment, hidden_context or synthetic continuation message. Source retained on failure; original quota remains authoritative.",
			"cost":         "No extra upstream reads or database writes on successful ordinary turns. Default fork budget 8000 ms, at most 2 targets, 5 minute negative cache per source conversation/model. Recovery evidence writes only on quota-failed tool turns, bounded by 2 seconds.",
		},
		"quota_tool_evidence": gin.H{
			"mode":          "tool_evidence",
			"trigger":       "An upstream quota stop during generation or after accepting a receipt, with sufficient evidence and no unresolved tool or container.",
			"transport":     "An eligible account opens its own conversation with the caller's client tools and reads the scoped context through a new internal tool result. Original calls and accepted receipts remain historical data.",
			"verification":  "The candidate acknowledges the record, matches any source-text suffix, and returns either a fresh validated client call or a nonempty final answer. The logical session is preserved. The account that issued a new call owns its receipt. Known Claude Code Read calls can read a file again with a fresh ID. Other actions are checked against recorded fingerprints.",
			"unavailable":   "Native quota recovery failure returns native_quota_paused with the original quota cause. A validation failure after a verified handoff returns native_continuation_paused with the validation cause and continuation_phase. Both return continuation_status=paused and retryable=false, with HTTP 424 or an error event if the stream is already open.",
			"notification":  "Successful handoff is identified by X-Native-Continuation-Mode or a native_continuation SSE comment on an open stream. The admin live log shows candidate opening, record acknowledgement and the wait for usable output.",
			"configuration": "Enabled by default with NATIVE_QUOTA_FORK. NATIVE_QUOTA_CONTEXT_RECOVERY=false disables this fallback.",
		},
		"system_transport":   "A single inline copy when supplied on a new conversation or when changed. Unchanged instructions are carried by the existing conversation. Claude.ai provides conversation text rather than an API system role.",
		"web_internal_tools": "First-party Claude.ai activity, including Artifact and tool_search, stays upstream. Registered client tools retain their exact names and call IDs. An explicit first_party marker takes precedence over a client name collision.",
		"tool_updates": gin.H{
			"web_display_events":     "tool_use_block_update_delta is diagnostic metadata only; new fields never change executable identity/input. Late tool display and thinking summary events do not reopen completed API blocks.",
			"client_call_delivery":   "Client tool calls are emitted only after complete JSON object validation, in UTF-8 chunks up to 16 KiB; schemas and original call IDs remain native. Text continues streaming normally.",
			"during_tool_results":    "Additions, reordering and description/cache/streaming-hint changes are accepted without interrupting result submission. New definitions take effect at the next completion boundary; active schemas and executors remain fixed.",
			"at_completion_boundary": "Tools may be replaced or cleared with an explicit empty array. Omitted tools inherit the saved configuration.",
			"conflicts":              "Changing/removing active schemas or executors returns 409. All routes return 422 for lost/failed sessions and consumed results. Retry advice is false for permanent errors and session_busy remains retryable.",
			"closed_stream":          "An unrecoverable tool-result stream returns native_session_failed with retryable=false and the original cause code/status. A closed stream cannot be restored by replaying results; fresh quota/capacity failures remain 429 with Retry-After.",
		},
		"session_lifetime": gin.H{
			"api_turn_timeout_seconds": 1200, "idle_expiry_seconds": 300, "terminal_tool_grace_seconds": 45, "failure_diagnostics_seconds": 900,
			"pending_tool_idle_expiry_seconds": 3600,
			"persistence":                      "Live completion streams survive tool yields but cannot survive process restarts or upstream tool-result deadlines.",
			"completed_turns":                  "With automatic chat deletion disabled, a completed turn can reopen its original web conversation after idle eviction or a gateway restart, using the same API key and session ID or latest retained tool call ID. Resend tools and instructions when opening a cold session. Availability depends on the original account and web conversation.",
			"abandonment":                      "Failure, cancellation, expiry and graceful shutdown attempt a bounded stop_response scoped to the original completion_request_id; a stop can still fail upstream.",
		},
		"request_retries": gin.H{
			"idempotency_header": "Idempotency-Key",
			"automatic_scope":    "Claude Code streaming requests with matching native payload and client session headers, when available, within the authenticated API key and endpoint",
			"duplicate":          "HTTP 422 with retryable=false, the original request ID and its session ID when known. The original stream or result can be inspected by its request ID.",
			"retention":          "One running gateway process. Records live through the original request, then 90 seconds for ordinary automatic matches or 15 minutes for explicit keys, uncertain failures and tool handoffs.",
			"stream_disconnect":  "Failed writes or flushes cancel the request. An unconfirmed upstream completion is stopped by its own completion ID and is treated as unsafe to retry.",
		},
		"thinking": gin.H{
			"mode": "adaptive", "default_effort": "high",
			"accepted_effort_levels": []string{"low", "medium", "high", "xhigh", "max"},
			"anthropic_parameter":    "output_config.effort", "chat_parameter": "reasoning_effort", "responses_parameter": "reasoning.effort",
			"forwarding":        "Exact effort value is sent to Claude.ai; upstream model/account acceptance is not verified. No max-to-xhigh downgrade.",
			"change_boundary":   "A new completion/user turn; an already open tool-result stream retains its original effort.",
			"web_summary_delta": "Public thinking_summary_delta is emitted as OpenAI reasoning progress as it arrives and is stored as diagnostic metadata.",
			"anthropic_output":  "Only upstream-signed thinking and nonempty redacted data are emitted. Signed thinking is buffered until block completion; signatures are never synthesized.",
			"openai_output":     "Chat streams reasoning_content and Responses streams reasoning summary deltas. A block with no summary updates exposes its available reasoning text at completion.",
		},
		"server_tools":   []string{"web_search_*", "web_fetch_*", "code_execution_*", "tool_search_tool_regex*", "tool_search_tool_bm25*", "advisor_*"},
		"client_tools":   []string{"function", "bash_*", "text_editor_*", "computer_*"},
		"openai_aliases": gin.H{"web_search": "web_search_20250305", "code_interpreter": "code_execution_20250825"},
		"bridges": gin.H{
			"mcp":                    "gateway executes remote Streamable HTTP MCP tools",
			"free_text":              "Single string JSON argument. Codex apply_patch Lark and RE2-compatible regex formats are validated locally before the custom tool call is delivered.",
			"responses_tool_results": "Text and inline base64 image output items use structured Claude web tool_result content.",
			"image_tool_results":     "Inline image sources retain their bytes and media type. The web transport adds the required file_name to its wire copy. Original receipt evidence remains unchanged.",
			"chat_tool_media":        "Claude Code media linked by [From the result of NAME (tool call ID):] is restored to the matching current tool result. Inline base64 image_url blocks use native image content. Unlinked media is rejected without guessing its tool ID.",
			"rejected_tool_results":  "Invalid media or content for an authenticated pending result pauses the task with HTTP 424, native_tool_result_paused and retryable=false. The original completion receives a bounded stop request. Unknown, historical and concurrently consumed call IDs cannot cancel a different pending tool.",
			"tool_result_errors":     "Explicit is_error is honored on all three routes. For Claude Code Chat Completions requests that omit it, known local error wrappers infer it.",
			"tool_result_context":    "Accompanying user text is appended to the last upstream tool result. After a successful recognized Claude Code terminal-tool receipt, a separate user message starts a new completion in the same conversation. SubagentHandback and the Claude Agent SDK StructuredOutput contract have a 45-second receipt grace period before abandoned streams are cleaned up.",
		},
		"web_search":             "Direct search and compatible direct web_fetch use the Claude.ai hosted browser. Claude.ai chooses the search mode. An explicit mode=standard or extended on web_search is sent as a per-request preference.",
		"web_tool_compatibility": "On a pre-stream HTTP 400 invalid_request_error, requests with direct browsing may retry once without optional Claude API server tool descriptors. Client tools, overrides, and requests with deferred tools or programmatic caller dependencies retain their original requirements. The fallback reports X-Native-Tools-Omitted and logs the omitted types.",
		"structured_output":      "Standalone object outputs on Messages, Chat Completions and Responses use a native tool schema and local JSON Schema validation before SSE or JSON publication. This validates successful replies without grammar-constrained decoding. External schema resources and mixing structured output with caller tools or live sessions are unsupported.",
		"unsupported":            []string{"grammar constrained decoding", "unrecognized Lark grammars", "OpenAI cached web search", "OpenAI Responses WebSocket", "OpenAI vector stores/file_search", "OpenAI file/container IDs", "MCP interactive approval", "MCP legacy SSE transport", "tool_choice other than auto", "strict tool argument decoding", "purchased API balance endpoints"},
		"note":                   "Hosted tool availability and accepted tool versions depend on the Claude.ai account and web backend.",
	})
}
