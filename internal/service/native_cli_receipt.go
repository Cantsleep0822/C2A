package service

import (
	"encoding/json"
	"strings"
)

// Only successful, single-block control receipts emitted by these CLI tools
// have a fixed renderer. Never parse instructions in a file, command result,
// MCP response, an answer to a question, or an edited/approved plan.
const (
	cliEnteredPlan = `Entered plan mode. You should now focus on exploring the codebase and designing an implementation approach.

In plan mode, you should:
1. Thoroughly explore the codebase to understand existing patterns
2. Identify similar features and architectural approaches
3. Consider multiple approaches and their trade-offs
4. Use AskUserQuestion if you need to clarify the approach
5. Design a concrete implementation strategy
6. When ready, use ExitPlanMode to present your plan for approval

Remember: DO NOT write or edit any files yet. This is a read-only exploration and planning phase.`
	cliExitedNoPlan = "User has approved exiting plan mode. You can now proceed."
	cliNoWakeup     = "Loop stopped — any dynamic loop in this session is ended; there was no pending wakeup to cancel. If you are running a fixed-interval /loop (a recurring cron), it is NOT stopped by this call — cancel it with CronDelete. If you armed a Monitor for this loop, TaskStop it now. Then write the loop's outcome for the user as ordinary visible response text — and end the turn."
	cliLoopStopped  = "Dynamic /loop stopped. No pending wakeup. Fixed cron jobs are separate (CronDelete). A final /loop iteration includes stopping its own Monitor (TaskStop) and reporting its outcome."
	cliPlanEntered  = "Entered plan mode."
	cliPlanExited   = "Exited plan mode."
)

func cliReceiptContract(name string, tools []map[string]any) bool {
	var prefix, field, kind string
	switch name {
	case "ScheduleWakeup":
		prefix, field, kind = "Schedule when to resume work in /loop dynamic mode", "stop", "boolean"
	case "EnterPlanMode":
		prefix = "Use this tool proactively when you're about to start a non-trivial implementation task."
	case "ExitPlanMode":
		prefix, field, kind = "Use this tool when you are in plan mode and have finished writing your plan", "allowedPrompts", "array"
	case "Skill":
		prefix, field, kind = "Invoke a skill.", "skill", "string"
	default:
		return false
	}
	for _, tool := range tools {
		if tool["name"] != name {
			continue
		}
		description, _ := tool["description"].(string)
		schema, _ := tool["input_schema"].(map[string]any)
		properties, _ := schema["properties"].(map[string]any)
		if !strings.HasPrefix(description, prefix) || schema["type"] != "object" || properties == nil {
			return false
		}
		if field == "" {
			return len(properties) == 0 && schema["additionalProperties"] == false
		}
		prop, _ := properties[field].(map[string]any)
		return prop["type"] == kind
	}
	return false
}

// A Markdown heading on its own could also be an actual user follow-up.
// External skills carry a directory preamble. The CLI's built-in references
// arrive without it, with a title tied to the invoked skill.
func cliSkillReference(name, text string) bool {
	if strings.HasPrefix(text, "Base directory for this skill: ") {
		return true
	}
	switch name {
	case "keybindings-help":
		return strings.HasPrefix(text, "# Keybindings Skill\n")
	case "workflow-authoring":
		return strings.HasPrefix(text, "# Workflow authoring reference\n")
	}
	return false
}

// Keep raw ingress untouched. The projection belongs to the pending call
// verified by the session, never a name supplied in the client's history.
func (s *nativeSession) cliReceipt(r *NativeRequest, result NativeResult, system, inline string) (NativeResult, string) {
	call := s.pendingCalls[result.ID]
	if result.IsError || call.ID != result.ID || call.Type != "tool_use" || call.WebInternal || s.managed[call.Name] != nil {
		return result, ""
	}
	if call.Name == "SubagentHandback" {
		if strings.HasPrefix(inline, "The coordinator sent a message while you were working:\n") &&
			strings.HasSuffix(inline, "\n\nAddress this before completing your current task.") &&
			nativeTerminalClientTool(call.Name, s.tools, s.system) {
			return result, inline
		}
		return result, ""
	}
	if !cliReceiptContract(call.Name, s.tools) {
		return result, ""
	}
	text, ok := recoveryResultValue(result.Content).(string)
	if !ok || text == "" {
		return result, ""
	}
	var args map[string]any
	if json.Unmarshal(call.Input, &args) != nil || args == nil {
		return result, ""
	}
	switch call.Name {
	case "Skill":
		name, _ := args["skill"].(string)
		if name != "" && text == "Launching skill: "+name && cliSkillReference(name, inline) {
			return result, "Skill reference:\n" + inline
		}
	case "ScheduleWakeup":
		// No active wakeup was cancelled. Never apply a loop-only end-of-turn
		// instruction to an unrelated task. Real scheduled ticks keep theirs.
		if text == cliNoWakeup && len(args) == 1 && args["stop"] == true {
			result.Content = cliLoopStopped
		}
	case "EnterPlanMode":
		if text == cliEnteredPlan && len(args) == 0 && strings.HasPrefix(system, "Plan mode is active. You MUST NOT make any edits") &&
			strings.Contains(system, "## Plan File Info:") && strings.Contains(system, "## Plan Workflow") {
			result.Content = cliPlanEntered
		}
	case "ExitPlanMode":
		if text == cliExitedNoPlan && len(args) == 0 {
			result.Content = cliPlanExited
		}
	}
	if updated, ok := result.Content.(string); ok && updated != text {
		r.Observe.record(NativeObservation{Stage: "cli_control_result", Reason: call.Name})
	}
	return result, ""
}
