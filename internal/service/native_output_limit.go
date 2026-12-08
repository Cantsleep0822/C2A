package service

import "encoding/json"

func nativeOutputExhausted() *NativeError {
	return &NativeError{Status: 424, Code: "native_output_exhausted", NoRetry: true,
		Message: "Claude.ai exhausted this completion's output budget before producing a complete answer or client tool. Any incomplete tool arguments were never delivered or executed; the original evidence is retained for continuation"}
}

// Tool arguments are buffered until validation. When max_tokens cuts them
// short, preserve the exact fragment as diagnostic data, never as executable
// input. A new candidate can finish the task with a fresh, complete call.
func nativeUndeliveredPartialTool(block NativeBlock) bool {
	return block.Type == "tool_use" && !block.WebInternal && block.ToolBlocked &&
		block.Field("input_incomplete") == true && block.Field("gateway_delivery") == "not_delivered"
}

func markNativePartialTool(block *NativeBlock, fragment string) {
	block.ToolBlocked = true
	block.Set("input_incomplete", true)
	block.Set("gateway_delivery", "not_delivered")
	block.Set("input_json_partial", fragment)
	// MarshalJSON cannot embed invalid RawMessage. The lossless fragment above
	// carries the partial value; {} is only the non-executable display shell.
	block.Input = json.RawMessage(`{}`)
}
