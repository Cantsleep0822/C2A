package service

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Claude.ai's tool_search discovers connected integrations, not arbitrary
// caller schemas. Use the existing result receiver for explicit API searches.
// Neither the search text nor the results can extend the registered catalog.
func discoveryDescriptor(family string) map[string]any {
	key, kind := "query", "keywords"
	if family == "tool_search_tool_regex" {
		key, kind = "pattern", "an RE2 regular expression"
	}
	return map[string]any{
		"name": family, "description": "Find registered tools by " + kind + " in names, descriptions and parameters.",
		"input_schema": map[string]any{
			"type": "object", "properties": map[string]any{key: map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000}},
			"required": []string{key}, "additionalProperties": false,
		},
	}
}

func discoveryText(tool map[string]any) string {
	var text strings.Builder
	add := func(value any) {
		if v, ok := value.(string); ok && v != "" {
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(v)
		}
	}
	add(tool["name"])
	if inner, ok := tool["custom"].(map[string]any); ok {
		tool = inner
	}
	add(tool["description"])
	schema, _ := tool["input_schema"].(map[string]any)
	fields, _ := schema["properties"].(map[string]any)
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, key := range names {
		add(key)
		prop, _ := fields[key].(map[string]any)
		add(prop["description"])
	}
	return text.String()
}

func searchTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

func lookupTools(tools []map[string]any, call NativeBlock) ([]string, bool) {
	var in struct {
		Pattern, Query string
		Limit          *int
	}
	if json.Unmarshal(call.Input, &in) != nil {
		return nil, false
	}
	n := 5
	if in.Limit != nil {
		n = *in.Limit
	}
	if n < 1 || n > 10000 {
		return nil, false
	}
	var expr *regexp.Regexp
	var terms []string
	if call.Name == "tool_search_tool_regex" {
		if in.Pattern == "" || utf8.RuneCountInString(in.Pattern) > 200 {
			return nil, false
		}
		// Match names and fields on separate lines, case-insensitively by
		// default. An explicit (?-i) in the pattern still takes precedence.
		re, err := regexp.Compile("(?im)" + in.Pattern)
		if err != nil {
			return nil, false
		}
		expr = re
	} else {
		if len(in.Query) > 4096 {
			return nil, false
		}
		terms = searchTokens(in.Query)
		if len(terms) == 0 || len(terms) > 128 {
			return nil, false
		}
	}
	type match struct {
		name   string
		length int
		counts map[string]int
		score  float64
	}
	var matches []match
	df := make(map[string]int, len(terms))
	for _, term := range terms {
		df[term] = 0
	}
	totalWords, docs := 0, 0
	for _, tool := range tools {
		typ, _ := tool["type"].(string)
		if _, server := BuiltinToolKind(typ); server {
			continue
		}
		name, _ := tool["name"].(string)
		text := discoveryText(tool)
		if expr != nil {
			if expr.MatchString(text) {
				matches = append(matches, match{name: name})
				if len(matches) == n {
					break
				}
			}
			continue
		}
		words := searchTokens(text)
		totalWords += len(words)
		docs++
		var counts map[string]int
		for _, word := range words {
			if _, ok := df[word]; ok {
				if counts == nil {
					counts = make(map[string]int)
				}
				if counts[word] == 0 {
					df[word]++
				}
				counts[word]++
			}
		}
		if len(counts) > 0 {
			matches = append(matches, match{name: name, length: len(words), counts: counts})
		}
	}
	if expr == nil && len(matches) > 0 {
		// BM25, k1 = 1.2, b = 0.75. Keep request order for equal scores.
		avg := float64(totalWords) / float64(docs)
		for i := range matches {
			m := &matches[i]
			for _, term := range terms {
				tf := float64(m.counts[term])
				freq := float64(df[term])
				idf := math.Log1p((float64(docs) - freq + 0.5) / (freq + 0.5))
				m.score += idf * tf * 2.2 / (tf + 1.2*(0.25+0.75*float64(m.length)/avg))
			}
		}
		sort.SliceStable(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	}
	names := make([]string, 0, min(n, len(matches)))
	for _, m := range matches[:min(n, len(matches))] {
		names = append(names, m.name)
	}
	return names, true
}

func (s *nativeSession) runDiscovery(ctx context.Context, call NativeBlock) (NativeBlock, error) {
	names, valid := lookupTools(s.tools, call)
	result := NativeBlock{Type: "tool_search_tool_result"}
	result.Set("tool_use_id", call.ID)
	receipt := NativeResult{ID: call.ID}
	if valid {
		refs := make([]map[string]string, len(names))
		for i, name := range names {
			refs[i] = map[string]string{"type": "tool_reference", "tool_name": name}
		}
		result.Set("content", map[string]any{"type": "tool_search_tool_search_result", "tool_references": refs})
		// The web receiver has all schemas already. Return only the matching
		// names, as JSON data, without re-injecting schemas or instructions.
		raw, _ := json.Marshal(names)
		receipt.Content = string(raw)
	} else {
		receipt.IsError, receipt.Content = true, "invalid_tool_input"
		result.Set("content", map[string]string{"type": "tool_search_tool_result_error", "error_code": "invalid_tool_input"})
	}
	if err := s.backend.Submit(ctx, receipt); err != nil {
		return NativeBlock{}, err
	}
	delete(s.serverPending, call.ID)
	return result, nil
}
