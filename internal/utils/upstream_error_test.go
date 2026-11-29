package utils

import "testing"

func TestUpstreamErrorLabelsNeverExposeRawMessages(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"error":{"type":"conflict_error","message":"generation already in progress; token=secret"}}`, "generation_already_in_progress"},
		{`{"error":{"type":"not_found_error","message":"private account and request"}}`, "not_found_error"},
		{`{"code":"permission_denied","message":"secret"}`, "permission_denied"},
		{`{"error":{"type":"secret-token","message":"private"}}`, ""},
		{`<html>private</html>`, ""},
	} {
		if got := UpstreamErrorLabel([]byte(tc.body)); got != tc.want {
			t.Fatalf("unsafe classification: %q", got)
		}
	}
}
