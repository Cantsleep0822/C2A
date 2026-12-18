package service

import (
	"regexp"
	"strings"
)

// Only a literal answer or an explicit prohibition can narrow the registry.
// "Read-only" on its own still permits legitimate research and file reads.
var workflowLiteralReply = regexp.MustCompile(`(?i)^(?:read[- ]only[.:]?\s+)?` +
	`(?:reply|respond|return|output)(?: with)? (?:exactly|only)(?: (?:the )?(?:single )?word)?` +
	`[ :]+["']?[\pL\pN_-]{1,128}["']?[.!]?$|^(?:只读[。.]\s*)?(?:仅|只)(?:回复|返回|输出)(?:一个词|单词)?[：:\s]+[“"]?[\pL\pN_-]{1,128}[”"]?[。.]?$`)
var workflowNoTools = regexp.MustCompile(`(?i)(?:^|[.!?]\s+)(?:do not|don't|never) (?:call|use) (?:any )?tools?(?: except StructuredOutput)?(?:[.!]|$)`)

// Claude Code indents the contents of both frames. Match the frames only at
// column zero, in order. Quoted requests and nested examples have no effect.
func workflowFrames(text string) (task, adjusted string) {
	const request = "[Workflow harness — user request] The harness relays,"
	const computed = "[Workflow harness — computed task] The task text below was computed at runtime by a workflow script."
	before, rest, ok := strings.Cut(text, request)
	if !ok || before != "" && (!strings.HasSuffix(before, "\n") || !ClaudeCodeReminderOnly(before)) {
		return "", text
	}
	relayed, taskFrame, ok := strings.Cut(rest, "\n"+computed)
	intro, userText, hasUser := strings.Cut(relayed, "\n")
	if !ok || !hasUser || !strings.HasSuffix(strings.TrimSuffix(intro, "\r"), "this request wins:") || !strings.HasPrefix(userText, "  ") {
		return "", text
	}
	header, body, ok := strings.Cut(taskFrame, "\n")
	if !ok || !strings.HasSuffix(strings.TrimSuffix(header, "\r"), "The computed task text follows:") || !strings.HasPrefix(body, "  ") {
		return "", text
	}
	for _, frame := range []string{userText, body} {
		for line := range strings.SplitSeq(frame, "\n") {
			if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "  ") {
				return "", text
			}
		}
	}
	// Both CLI frames share one web prompt. Correct only the harness's
	// location reference. The relayed request and script stay verbatim.
	adjusted = text
	if updated := strings.Replace(intro, "the computed task text that follows in the next turn", "the computed task text that follows in the next block", 1); updated != intro {
		adjusted = before + request + updated + "\n" + userText + "\n" + computed + taskFrame
	}
	return strings.TrimSpace(body), adjusted
}

// LimitWorkflowTools is invoked only for a new Claude Code workflow agent.
// Preserve both original frames, including the user's limits. Never invent
// an answer, a result schema or a tool from the text of a script.
func (r *NativeRequest) LimitWorkflowTools() {
	if !r.ClaudeCode || r.HasToolHistory || r.ResumeID != "" || r.PreviousResponseID != "" ||
		r.Continue || len(r.Results) != 0 {
		return
	}
	task, adjusted := workflowFrames(r.Text)
	r.Text = adjusted
	if !workflowLiteralReply.MatchString(task) && !workflowNoTools.MatchString(task) {
		return
	}
	r.workflowReplyOnly = true
	r.ToolsProvided = true
	var output []map[string]any
	if !r.NoTools && r.Managed["StructuredOutput"] == nil && nativeTerminalClientTool("StructuredOutput", r.Tools, r.System) {
		for _, tool := range r.Tools {
			if tool["name"] == "StructuredOutput" {
				output = []map[string]any{tool}
				break
			}
		}
	}
	r.Tools, r.Managed, r.Freeform = output, nil, nil
	r.Observe.record(NativeObservation{Stage: "workflow_reply_only"})
}
