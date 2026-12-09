package utils

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var mediaDataURI = regexp.MustCompile(`data:[^;,\s]+;base64,[A-Za-z0-9+/=_-]+`)

func RequestLog(raw json.RawMessage) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if len(bytes.Trim(raw[decoder.InputOffset():], " \t\r\n")) != 0 {
		return nil, errors.New("unexpected data after JSON request")
	}
	return json.Marshal(RedactMedia(value))
}

func RedactMedia(value any) any {
	switch item := value.(type) {
	case map[string]any:
		if item["type"] == "base64" {
			if data, ok := item["data"].(string); ok {
				item["data"] = fmt.Sprintf("[媒体内容未保存，Base64 字符数 %d]", len(data))
			}
		}
		for key, child := range item {
			switch strings.ToLower(key) {
			case "authorization", "authorization_token", "api_key", "apikey", "x-api-key", "sessionkey", "cookie", "password", "auth_token":
				item[key] = "[redacted]"
				continue
			}
			if key == "image_url" {
				if image, ok := child.(map[string]any); ok {
					if data, ok := image["url"].(string); ok && !strings.HasPrefix(data, "data:") && !strings.HasPrefix(data, "https://") && !strings.HasPrefix(data, "http://") {
						image["url"] = fmt.Sprintf("[图片内容未保存，字符数 %d]", len(data))
					}
				}
				if data, ok := child.(string); ok && !strings.HasPrefix(data, "data:") && !strings.HasPrefix(data, "https://") && !strings.HasPrefix(data, "http://") {
					item[key] = fmt.Sprintf("[图片内容未保存，字符数 %d]", len(data))
					continue
				}
			}
			item[key] = RedactMedia(child)
		}
	case []any:
		for i, child := range item {
			item[i] = RedactMedia(child)
		}
	case string:
		if !strings.Contains(item, ";base64,") {
			return item
		}
		return mediaDataURI.ReplaceAllStringFunc(item, func(media string) string {
			metadata, payload, _ := strings.Cut(media, ";base64,")
			return fmt.Sprintf("[媒体内容未保存，类型 %s，Base64 字符数 %d]", strings.TrimPrefix(metadata, "data:"), len(payload))
		})
	}
	return value
}
