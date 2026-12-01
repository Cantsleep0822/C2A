package utils

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMirrorDiagnosticsRetainShapeWithoutValues(t *testing.T) {
	shape := MirrorRequestShape([]byte(`{"prompt":[{"text":"secret"}],"model":null,"tools":[],"private-key":"secret","cookie":"session=secret"}`))
	if len(shape) != 3 || shape["prompt"] != "array" || shape["model"] != "null" || shape["tools"] != "array" {
		t.Fatalf("unexpected shape: %v", shape)
	}
	issues := UpstreamValidationIssues([]byte(`{"error":{"details":[{"loc":["body","model"],"type":"string_type","msg":"secret","input":"secret"},{"loc":["body","tools",0,"secret-key"],"type":"missing","ctx":{"secret":"secret"}},{"type":"secret-code"}]}}`))
	data, _ := json.Marshal(issues)
	if len(issues) != 2 || strings.Contains(string(data), "secret") || !strings.Contains(string(data), "body.model:string_type") || !strings.Contains(string(data), "body.tools.[].*:missing") {
		t.Fatalf("unsafe or missing validation diagnosis: %s", data)
	}
	for _, body := range []string{`<html>secret</html>`, strings.Repeat("x", (1<<20)+1), `{"invalid"`} {
		if len(UpstreamValidationIssues([]byte(body))) != 0 || MirrorRequestShape([]byte(body)) != nil {
			t.Fatal("invalid or oversized diagnostics were retained")
		}
	}
}
