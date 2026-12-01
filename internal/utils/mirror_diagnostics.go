package utils

import (
	"encoding/json"
	"sort"
	"strings"
)

// Keep only known field names and JSON kinds. Prompts, values, unknown keys,
// validation prose and credentials must never enter mirror diagnostic metadata.
var mirrorFields = map[string]bool{
	"prompt": true, "model": true, "tools": true, "attachments": true,
	"files": true, "sync_sources": true, "personalized_styles": true,
	"parent_message_uuid": true, "completion_request_id": true,
	"rendering_mode": true, "timezone": true, "effort": true,
	"locale": true, "text": true, "name": true, "input_schema": true,
	"extracted_content": true, "type": true,
}

func MirrorRequestShape(data []byte) map[string]string {
	var body map[string]json.RawMessage
	if len(data) > 1<<20 || json.Unmarshal(data, &body) != nil {
		return nil
	}
	shape := map[string]string{}
	for key, value := range body {
		if !mirrorFields[key] {
			continue
		}
		typ := "number"
		value = []byte(strings.TrimSpace(string(value)))
		if len(value) == 0 {
			continue
		}
		switch value[0] {
		case '"':
			typ = "string"
		case '[':
			typ = "array"
		case '{':
			typ = "object"
		case 'n':
			typ = "null"
		case 't', 'f':
			typ = "boolean"
		}
		shape[key] = typ
	}
	return shape
}

// Validation servers vary between error.details, detail[] and errors[]. Retain
// only recognized location segments and fixed error codes, never input or msg.
func UpstreamValidationIssues(data []byte) []string {
	if len(data) > 1<<20 {
		return nil
	}
	var body any
	if json.Unmarshal(data, &body) != nil {
		return nil
	}
	issues := map[string]bool{}
	var walk func(any, int)
	walk = func(value any, depth int) {
		if depth > 6 || len(issues) >= 8 {
			return
		}
		switch item := value.(type) {
		case []any:
			for _, child := range item[:min(len(item), 32)] {
				walk(child, depth+1)
			}
		case map[string]any:
			code, _ := item["type"].(string)
			switch code {
			case "missing", "string_type", "list_type", "dict_type", "model_type", "bool_type", "int_type", "float_type", "literal_error", "enum", "extra_forbidden", "json_invalid", "uuid_parsing", "uuid_type", "value_error", "type_error.str", "type_error.list", "type_error.dict", "value_error.missing":
				var path []string
				location, _ := item["loc"].([]any)
				for _, part := range location[:min(len(location), 8)] {
					switch p := part.(type) {
					case string:
						if p == "body" || mirrorFields[p] {
							path = append(path, p)
						} else {
							path = append(path, "*")
						}
					case float64:
						path = append(path, "[]")
					}
				}
				label := code
				if len(path) > 0 {
					label = strings.Join(path, ".") + ":" + code
				}
				issues[label] = true
			}
			for _, key := range []string{"error", "details", "detail", "errors"} {
				walk(item[key], depth+1)
			}
		}
	}
	walk(body, 0)
	result := make([]string, 0, len(issues))
	for issue := range issues {
		result = append(result, issue)
	}
	sort.Strings(result)
	return result
}
