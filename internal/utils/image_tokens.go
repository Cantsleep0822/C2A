package utils

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
)

// APIImageSource recognizes media envelopes, never arbitrary text or tool
// arguments containing a URL. The caller decides how to handle remote sources.
func APIImageSource(block map[string]any) (map[string]any, bool) {
	kind, _ := block["type"].(string)
	if kind == "image" {
		source, ok := block["source"].(map[string]any)
		return source, ok
	}
	if kind != "image_url" && kind != "input_image" {
		return nil, false
	}
	var url string
	switch value := block["image_url"].(type) {
	case string:
		url = value
	case map[string]any:
		url, _ = value["url"].(string)
	}
	if url == "" {
		return nil, false
	}
	if media, data, ok := strings.Cut(url, ";base64,"); ok && strings.HasPrefix(media, "data:image/") {
		return map[string]any{"type": "base64", "media_type": strings.TrimPrefix(media, "data:"), "data": data}, true
	}
	return map[string]any{"type": "url", "url": url}, true
}

// Tool arguments and schemas are executable data, not message media. The
// top-level Responses input, including an object, is still message content.
func ToolArgumentField(parent map[string]any, key string) bool {
	if key == "arguments" || key == "input_schema" || key == "parameters" {
		return true
	}
	if key != "input" {
		return false
	}
	switch parent["type"] {
	case "tool_use", "server_tool_use", "mcp_tool_use", "function_call":
		return true
	}
	return false
}

// EstimateContentTokens excludes image encodings from text tokenization. It is
// still an estimate: the website does not expose a Claude tokenizer contract.
func EstimateContentTokens(value any) int {
	if s, ok := value.(string); ok {
		return EstimateTokens(s)
	}
	if raw, ok := value.(json.RawMessage); ok {
		var decoded any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if decoder.Decode(&decoded) != nil {
			return 0
		}
		value = decoded
	}
	clean, images := withoutImageData(value)
	data, err := json.Marshal(clean)
	if err != nil {
		return 0
	}
	return EstimateTokens(string(data)) + images
}

// Tool results already contain JSON values. Clone only paths with media,
// leaving the exact original content available to delivery and recovery.
func withoutImageData(value any) (any, int) {
	total := 0
	switch v := value.(type) {
	case map[string]any:
		if source, ok := APIImageSource(v); ok {
			return map[string]string{"type": "image"}, EstimateImageTokens(source)
		}
		var out map[string]any
		for k, child := range v {
			if ToolArgumentField(v, k) {
				continue
			}
			if clean, n := withoutImageData(child); n != 0 {
				if out == nil {
					out = maps.Clone(v)
				}
				out[k] = clean
				total += n
			}
		}
		if out != nil {
			return out, total
		}
	case []any:
		var out []any
		for i, child := range v {
			if clean, n := withoutImageData(child); n != 0 {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = clean
				total += n
			}
		}
		if out != nil {
			return out, total
		}
	}
	return value, 0
}

// Use a bounded vision approximation after scaling to the usual image
// envelope. Unknown dimensions use a bounded estimate; no network fetch occurs.
func EstimateImageTokens(source map[string]any) int {
	data, _ := source["data"].(string)
	if source["type"] != "base64" || data == "" {
		return 1600
	}
	return estimateImageStream(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
}

func EstimateImageBytes(data []byte) int {
	return estimateImageStream(bytes.NewReader(data))
}

func estimateImageStream(data io.Reader) int {
	header := bufio.NewReaderSize(io.LimitReader(data, 256<<10), 1024)
	prefix, _ := header.Peek(30)
	w, h := webpDimensions(prefix)
	if w == 0 || h == 0 {
		config, _, _ := image.DecodeConfig(header)
		w, h = config.Width, config.Height
	}
	if w <= 0 || h <= 0 {
		return 1600
	}
	wf, hf := float64(w), float64(h)
	scale := min(1.0, 1568/math.Max(wf, hf), math.Sqrt(1_150_000/(wf*hf)))
	return max(1, int(math.Ceil(wf*hf*scale*scale/750)))
}

func webpDimensions(b []byte) (int, int) {
	if len(b) < 30 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return 0, 0
	}
	u24 := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
	switch string(b[12:16]) {
	case "VP8X":
		return 1 + u24(b[24:27]), 1 + u24(b[27:30])
	case "VP8L":
		if b[20] == 0x2f {
			n := binary.LittleEndian.Uint32(b[21:25])
			return int(n&0x3fff) + 1, int((n>>14)&0x3fff) + 1
		}
	case "VP8 ":
		if bytes.Equal(b[23:26], []byte{0x9d, 0x01, 0x2a}) {
			return int(binary.LittleEndian.Uint16(b[26:28]) & 0x3fff), int(binary.LittleEndian.Uint16(b[28:30]) & 0x3fff)
		}
	}
	return 0, 0
}
