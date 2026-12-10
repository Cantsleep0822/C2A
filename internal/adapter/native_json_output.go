package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"claude2api/internal/service"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	nativeJSONOutputTool = "claude2api_json_output"
	nativeJSONSchemaURL  = "urn:claude2api:output-schema"
)

type embeddedSchemaLoader struct{}

func (embeddedSchemaLoader) Load(string) (any, error) {
	return nil, fmt.Errorf("external schema resources are unavailable")
}

// The private web API only exposes tool schemas. For a standalone formatted
// answer, use the same structured tool channel and validate before publication.
func prepareNativeJSONOutput(raw json.RawMessage, endpoint string, r *service.NativeRequest) (*jsonschema.Schema, error) {
	var body map[string]json.RawMessage
	_ = json.Unmarshal(raw, &body)
	format := body["response_format"]
	if endpoint != "chat/completions" {
		field := "output_config"
		if endpoint == "responses" {
			field = "text"
		}
		var options struct{ Format json.RawMessage }
		if value := body[field]; len(value) > 0 {
			if json.Unmarshal(value, &options) != nil {
				return nil, fmt.Errorf("%s must be an object", field)
			}
		}
		format = options.Format
		if endpoint == "messages" && (len(format) == 0 || string(format) == "null") {
			format = body["output_format"]
		}
	}
	if len(format) == 0 || string(format) == "null" {
		return nil, nil
	}
	var spec struct {
		Type       string
		Schema     json.RawMessage
		JSONSchema struct{ Schema json.RawMessage } `json:"json_schema"`
	}
	if json.Unmarshal(format, &spec) != nil {
		return nil, fmt.Errorf("structured output format must be an object")
	}
	switch spec.Type {
	case "text":
		return nil, nil
	case "json_object":
		spec.Schema = json.RawMessage(`{"type":"object"}`)
	case "json_schema":
		if endpoint == "chat/completions" {
			spec.Schema = spec.JSONSchema.Schema
		}
	default:
		return nil, fmt.Errorf("unsupported output format; see /v1/native/capabilities")
	}
	if len(r.Tools) != 0 || r.ResumeID != "" || r.HasToolHistory || len(r.Results) != 0 {
		return nil, fmt.Errorf("native structured output requires a standalone request without tools or tool history")
	}
	if len(spec.Schema) > 64<<10 {
		return nil, fmt.Errorf("structured output schema exceeds 64 KiB")
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(spec.Schema))
	object, ok := value.(map[string]any)
	if err != nil || !ok || object["type"] != "object" {
		return nil, fmt.Errorf("structured output requires an object JSON Schema")
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(embeddedSchemaLoader{})
	compiler.AssertFormat()
	if err := compiler.AddResource(nativeJSONSchemaURL, object); err != nil {
		return nil, fmt.Errorf("invalid structured output JSON Schema")
	}
	schema, err := compiler.Compile(nativeJSONSchemaURL)
	if err != nil {
		return nil, fmt.Errorf("invalid structured output JSON Schema; references must resolve within the supplied schema")
	}
	r.Tools = []map[string]any{{
		"name":         nativeJSONOutputTool,
		"description":  "Submit the complete final answer as the JSON object required by the API caller.",
		"input_schema": object,
	}}
	r.ToolsProvided = true
	r.CloseAfterTurn = true
	r.System = strings.TrimSpace(r.System + "\n\nUse the supplied claude2api_json_output tool once to return your final answer.")
	return schema, nil
}

func validatedNativeJSONOutput(schema *jsonschema.Schema, out service.NativeTurn) (string, error) {
	var answer strings.Builder
	for _, block := range out.Blocks {
		if block.WebInternal {
			continue
		}
		if out.StopReason == "tool_use" && block.Type == "tool_use" && block.Name == nativeJSONOutputTool {
			answer.Write(block.Input)
		}
		if out.StopReason == "end_turn" && block.Type == "text" {
			answer.WriteString(block.Text)
		}
	}
	if answer.Len() <= 1<<20 {
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(answer.String()))
		if _, ok := value.(map[string]any); err == nil && ok && schema.Validate(value) == nil {
			encoded, err := json.Marshal(value)
			if err == nil {
				return string(encoded), nil
			}
		}
	}
	return "", &service.NativeError{Status: 502, Code: "native_structured_output_invalid", Message: "Claude.ai did not return a complete JSON object matching the requested schema"}
}
