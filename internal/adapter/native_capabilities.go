package adapter

import (
	"claude2api/internal/config"

	"github.com/gin-gonic/gin"
)

func NativeCapabilities(c *gin.Context) {
	c.JSON(200, gin.H{
		"protocol":             "native-web",
		"tool_choice":          []string{"auto", "none"},
		"previous_response_id": gin.H{"scope": "latest live Responses turn, same API credential, model and process", "branching": false, "persistent": false, "store_false_linkable": false},
		"upstream_verified":    false,
		"quota_continuation": gin.H{
			"mode":         "tool_evidence",
			"trigger":      "For an existing conversation rejected before generation, verify the terminal checkpoint using the source conversation. Quota stops in flight require a known delivery state.",
			"verification": "The gateway checks message ancestry, complete call/result pairs, supported media and tool fingerprints. It retains the original checkpoint until a candidate yields new validated output.",
			"limits":       "No cross-account conversation copy or pending tool transfer. Uncertain receipts, unverified images, sandbox state and live containers cannot be replayed.",
			"cost":         "Verification runs on recovery. No model probes on normal turns. Image receipts may add bounded fingerprints to the existing checkpoint.",
		},
		"quota_tool_evidence": gin.H{
			"mode":             "tool_evidence",
			"blocked_web_tool": "For a detected CLI workspace conflict or a blocked web action after a handoff, the gateway can resume once in the same conversation when a scoped stop, the last client receipt, matching visible text and absence of the blocked web action are verified. The same_conversation mode submits a short continuation, without repeating a tool receipt or uploading the record again.",
			"trigger":          "A confirmed quota limit on a new message after a verified completed turn, during generation or after accepting a receipt. A known exhausted window skips generation on the original account. Pending tools, unverified history and active containers prevent handoff.",
			"transport":        "An eligible account opens its own conversation with the caller's client tools and reads the scoped context through a new internal tool result. Original calls and accepted receipts remain historical data.",
			"verification":     "The candidate acknowledges the record, matches any source-text suffix, and returns either a fresh validated client call or a nonempty final answer. The logical session is preserved. The account that issued a new call owns its receipt. Known Claude Code Read calls can read a file again with a fresh ID. Other actions are checked against recorded fingerprints.",
			"unavailable":      "Native quota recovery failure returns native_quota_paused with the original quota cause. A validation failure after a verified handoff returns native_continuation_paused with the validation cause and continuation_phase. Both return continuation_status=paused and retryable=false, with HTTP 424 or an error event if the stream is already open.",
			"notification":     "Successful handoff is identified by X-Native-Continuation-Mode or a native_continuation SSE comment on an open stream. The admin live log shows candidate opening, record acknowledgement and the wait for usable output.",
			"configuration":    "Enabled by default with NATIVE_QUOTA_FORK. NATIVE_QUOTA_CONTEXT_RECOVERY=false disables evidence recovery. The FORK setting names are retained for compatibility.",
		},
		"system_transport":   "A single inline copy when supplied on a new conversation or when changed. Unchanged instructions are carried by the existing conversation. Claude.ai provides conversation text rather than an API system role.",
		"web_internal_tools": "Website-only tools stay upstream, including hosted MCP resources, sports data, plugin and skill lookup. New unmarked tool calls without a client registration wait privately for a matching upstream result. Exact client registrations retain precedence on unmarked streams.",
		"workflow_scope":     "For a recognized new Claude Code workflow step requesting only a fixed reply or explicitly forbidding tools, the gateway omits ordinary tools and permits only the client's declared StructuredOutput return channel. Unexpected tool requests stop delivery.",
		"web_approvals":      "Only one-time listings of built-in Claude Docs and visualize catalogs are allowed by default after a one-second grace period. CLAUDE_WEB_READONLY_SOURCES replaces that list (empty declines all, list:SOURCE allows listing, SOURCE also opts into restricted reads). Other unattended requests are declined. The gateway waits for the real result and never saves a grant.",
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
			"duplicate":          "Explicit duplicate keys return HTTP 422. An automatic retry of a paused turn retains HTTP 424 and retryable=false. Look up the original request ID when previous_failure is true.",
			"retention":          "One running gateway process. Records live through the original request, then 90 seconds for ordinary automatic matches or 15 minutes for explicit keys, uncertain failures and tool handoffs.",
			"stream_disconnect":  "Failed writes or flushes cancel the request. An unconfirmed upstream completion is stopped by its own completion ID and is treated as unsafe to retry.",
		},
		"thinking": gin.H{
			"mode": "adaptive", "default_effort": nil, "explicit_thinking_default_effort": "high",
			"accepted_effort_levels": config.EffortLevels(),
			"anthropic_parameter":    "output_config.effort", "chat_parameter": "reasoning_effort", "responses_parameter": "reasoning.effort",
			"forwarding":        "auto omits the upstream effort field and uses the web default. Fixed levels are forwarded as supplied. Explicit thinking without effort defaults to high. Independent Auto Mode reviews and session titles can use administrator overrides. Availability depends on the model and account.",
			"change_boundary":   "A new completion/user turn; an already open tool-result stream retains its original effort.",
			"web_summary_delta": "After the last verified record receipt, Chat can show provisional public summaries in reasoning_content. Overlap checks and Responses wait for verification. Reader content, hidden thinking and signatures from the candidate are excluded.",
			"anthropic_output":  "Only upstream-signed thinking and nonempty redacted data are emitted. Signed thinking is buffered until block completion; signatures are never synthesized.",
			"openai_output":     "Chat streams reasoning_content and Responses streams reasoning summary deltas. A block with no summary updates exposes its available reasoning text at completion.",
		},
		"server_tools":   []string{"web_search_*", "web_fetch_*", "code_execution_*", "tool_search_tool_regex*", "tool_search_tool_bm25*", "advisor_*"},
		"client_tools":   []string{"function", "bash_*", "text_editor_*", "computer_*"},
		"openai_aliases": gin.H{"web_search": "web_search_20250305", "code_interpreter": "code_execution_20250825"},
		"bridges": gin.H{
			"versioned_client_tools": "Known Bash, editor and computer descriptors use client JSON schemas on the web transport. Execution stays on the client.",
			"tool_search":            "Direct regex and BM25 tool searches match the registered catalog in the gateway. The web integration catalog is separate. The website receives the supplied schemas and controls context loading.",
			"code_execution":         "Direct Bash and file operations use the website sandbox. Programmatic callers and API container state require explicit upstream support.",
			"mcp":                    "gateway executes remote Streamable HTTP MCP tools",
			"free_text":              "Single string JSON argument. Codex apply_patch Lark and RE2-compatible regex formats are validated locally before the custom tool call is delivered.",
			"responses_tool_results": "Text and inline base64 image output items use structured Claude web tool_result content.",
			"image_tool_results":     "Inline image sources retain their bytes and media type. The web transport adds the required file_name to its wire copy. Original receipt evidence remains unchanged.",
			"chat_tool_media":        "Claude Code media linked by [From the result of NAME (tool call ID):] is restored to the matching current tool result. Inline base64 image_url blocks use native image content. Unlinked media is rejected without guessing its tool ID.",
			"rejected_tool_results":  "Invalid media or content for an authenticated pending result pauses the task with HTTP 424, native_tool_result_paused and retryable=false. The original completion receives a bounded stop request. Unknown, historical and concurrently consumed call IDs cannot cancel a different pending tool.",
			"tool_result_errors":     "All three routes honor explicit is_error, including false. Claude Code Chat Completions and Responses can recover an omitted error flag from the matching tool call and a recognized local error format.",
			"tool_result_context":    "Accompanying context and tool output retain distinct content blocks. Text after the receipt in the same user message stays with the receipt. After a successful recognized terminal-tool receipt, a separate user message starts a new completion in the same conversation. Receipt grace periods are 75 seconds for SubagentHandback and 45 seconds for the Claude Agent SDK StructuredOutput contract.",
			"client_workspace":       "Claude Code and versioned client tools request conversation-level sandbox isolation. The website controls its capabilities. Undeclared hosted filesystem operations are stopped and never converted into local calls. Hosted code execution requires an explicit declaration.",
			"tool_result_system":     "Claude Code runtime updates follow the tool output as separate reminder blocks. Other clients use a leading context block. A separate user turn after a terminal tool receives its update once. The web receiver has no sibling system role.",
			"claude_code_notices":    "Exact progress nudges and transport counters are filtered. Bound plan transitions and the no-pending-wakeup status use concise client state. Skill references and coordinator messages retain their source. Raw API request logs are unchanged.",
		},
		"web_search":             "Direct web_search defaults to an extended preference. Explicit mode=standard or extended takes precedence. Claude.ai chooses each actual input.mode. Fetch-only, programmatic and client tools receive no default search preference.",
		"web_search_limits":      "Direct web_search_v0 uses gateway limits (X-Native-Web-Search-Limits: gateway). max_uses counts hosted calls across receipts and pause_turn. Domain filters scope queries and check structured sources and citations before delivery. A violation stops the stream. The website can issue a request before the gateway sees it. These controls cannot guarantee network isolation or provider billing limits.",
		"web_tool_compatibility": "On a pre-stream HTTP 400 invalid_request_error, requests with direct browsing may retry once without optional Claude API server tool descriptors. Client tools, overrides, and requests with deferred tools or programmatic caller dependencies retain their original requirements. The fallback reports X-Native-Tools-Omitted and logs the omitted types.",
		"structured_output":      "Standalone object outputs on Messages, Chat Completions and Responses use a native tool schema and local JSON Schema validation before SSE or JSON publication. A complete text answer may have one outer JSON or unlabelled Markdown fence. Tool arguments are always raw JSON. External schema resources and mixing structured output with caller tools or live sessions are unsupported.",
		"unsupported":            []string{"grammar constrained decoding", "unrecognized Lark grammars", "OpenAI cached web search", "OpenAI Responses WebSocket", "OpenAI vector stores/file_search", "OpenAI file/container IDs", "MCP interactive approval", "MCP legacy SSE transport", "forced tool_choice (any, required, named)", "strict tool argument decoding", "purchased API balance endpoints"},
		"note":                   "Hosted tool availability and accepted tool versions depend on the Claude.ai account and web backend.",
	})
}
