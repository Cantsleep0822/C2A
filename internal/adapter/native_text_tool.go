package adapter

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
)

// These are the two apply_patch grammars emitted by Codex, with and without
// its optional environment selector. An unfamiliar Lark grammar needs its own
// implementation before the gateway can validate it.
const (
	patchGrammarHash    = "50b06e74592ca36baf0a0804a36d76aef1847b251c7b5b5bfd9bc81ec7794023"
	patchEnvGrammarHash = "1f1bb6528b7ab190a5542bc710053077515f5f800cd58e77f141820566ca4f20"

	patchBegin  = `\*\*\* Begin Patch\r?\n`
	patchEnv    = `(?:\*\*\* Environment ID: [^\r\n]+\r?\n)?`
	patchAdd    = `\*\*\* Add File: [^\r\n]+\r?\n(?:\+[^\r\n]*\r?\n)+`
	patchDelete = `\*\*\* Delete File: [^\r\n]+\r?\n`
	patchUpdate = `\*\*\* Update File: [^\r\n]+\r?\n(?:\*\*\* Move to: [^\r\n]+\r?\n)?` +
		`(?:(?:(?:@@(?: [^\r\n]+)?|[+ -][^\r\n]*)\r?\n)+(?:\*\*\* End of File\r?\n)?)?`
	patchBody = `(?:` + patchAdd + `|` + patchDelete + `|` + patchUpdate + `)+\*\*\* End Patch(?:\r?\n)?`
)

var (
	patchPattern    = regexp.MustCompile(`\A` + patchBegin + patchBody + `\z`)
	patchEnvPattern = regexp.MustCompile(`\A` + patchBegin + patchEnv + patchBody + `\z`)
)

func nativeTextInput(name string, format any) (map[string]any, *regexp.Regexp, error) {
	input := map[string]any{"type": "string"}
	if format == nil {
		return input, nil, nil
	}
	object, ok := format.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("custom tool %q format must be an object", name)
	}
	switch object["type"] {
	case nil, "", "text":
		return input, nil, nil
	case "grammar":
	default:
		return nil, nil, fmt.Errorf("custom tool %q requires format type text or grammar", name)
	}
	definition, _ := object["definition"].(string)
	if strings.TrimSpace(definition) == "" {
		return nil, nil, fmt.Errorf("custom tool %q requires a grammar definition", name)
	}
	switch object["syntax"] {
	case "lark":
		if name == "apply_patch" {
			normalized := strings.TrimSpace(strings.ReplaceAll(definition, "\r\n", "\n"))
			switch fmt.Sprintf("%x", sha256.Sum256([]byte(normalized))) {
			case patchGrammarHash:
				input["pattern"] = "^" + patchBegin + patchBody + "$"
				return input, patchPattern, nil
			case patchEnvGrammarHash:
				input["pattern"] = "^" + patchBegin + patchEnv + patchBody + "$"
				return input, patchEnvPattern, nil
			}
		}
		return nil, nil, fmt.Errorf("custom tool %q uses an unsupported Lark grammar; supported Lark formats are the Codex apply_patch grammars", name)
	case "regex":
		if _, err := regexp.Compile(definition); err != nil {
			return nil, nil, fmt.Errorf("custom tool %q requires an RE2-compatible regex grammar", name)
		}
		pattern, err := regexp.Compile(`\A(?:` + definition + `)\z`)
		if err != nil {
			return nil, nil, fmt.Errorf("custom tool %q requires an RE2-compatible regex grammar", name)
		}
		return input, pattern, nil
	default:
		return nil, nil, fmt.Errorf("custom tool %q requires grammar syntax lark or regex", name)
	}
}
