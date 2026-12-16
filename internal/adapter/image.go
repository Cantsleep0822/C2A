package adapter

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/utils"
)

const maxImageBytes = 20 << 20

var fetchImage = downloadImage

func normalizeImageSource(source, mediaType string) string {
	source = strings.TrimSpace(source)
	if source == "" || hasImageURLPrefix(source, "data:") || hasImageURLPrefix(source, "http://") || hasImageURLPrefix(source, "https://") {
		return source
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	return "data:" + mediaType + ";base64," + source
}

func prepareImages(ctx context.Context, sources []string) ([][]byte, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	images := make([][]byte, len(sources))
	var downloads []int
	var repeated map[int]int
	urls := make(map[string]int)
	for i, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if hasImageURLPrefix(source, "http://") || hasImageURLPrefix(source, "https://") {
			if index, ok := urls[source]; ok {
				if repeated == nil {
					repeated = make(map[int]int)
				}
				repeated[i] = index
			} else {
				urls[source] = i
				downloads = append(downloads, i)
			}
			continue
		}
		data, err := imageBytes(source)
		if err != nil {
			return nil, err
		}
		images[i] = data
	}
	err := prepareConcurrently(ctx, len(downloads), func(ctx context.Context, job int) error {
		index := downloads[job]
		data, err := fetchImage(ctx, sources[index])
		images[index] = data
		return err
	})
	if err != nil {
		return nil, err
	}
	for i, index := range repeated {
		images[i] = images[index]
	}
	return images, nil
}

func imageBytes(source string) ([]byte, error) {
	if hasImageURLPrefix(source, "data:") {
		header, payload, ok := strings.Cut(source, ",")
		if !ok || !strings.Contains(strings.ToLower(header), ";base64") {
			return nil, fmt.Errorf("图片 Data URI 格式错误")
		}
		source = payload
	}
	raw, err := decodeImageBase64(source)
	if err != nil {
		return nil, fmt.Errorf("图片 Base64 无效: %w", err)
	}
	return validateImage(raw)
}

func hasImageURLPrefix(source, prefix string) bool {
	return len(source) >= len(prefix) && strings.EqualFold(source[:len(prefix)], prefix)
}

// Apply the public endpoint check to every redirect. A configured proxy
// is trusted infrastructure and may itself have a local address.
type imageTransport struct{ direct, proxied *http.Transport }

func (t imageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("图片 URL 无效")
	}
	proxy, err := t.proxied.Proxy(req)
	if err != nil {
		return nil, err
	}
	if proxy == nil {
		return t.direct.RoundTrip(req)
	}
	if _, err := utils.ResolvePublic(req.Context(), u.Hostname()); err != nil {
		return nil, err
	}
	return t.proxied.RoundTrip(req)
}

func downloadImage(ctx context.Context, source string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, fmt.Errorf("图片 URL 无效")
	}
	direct := http.DefaultTransport.(*http.Transport).Clone()
	proxied := direct.Clone()
	direct.Proxy = nil
	direct.DialContext = utils.DialPublic
	if proxyURL := config.Get().Proxy; proxyURL != "" {
		proxy, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("代理 URL 无效")
		}
		proxied.Proxy = http.ProxyURL(proxy)
	}
	defer direct.CloseIdleConnections()
	defer proxied.CloseIdleConnections()
	client := &http.Client{Transport: imageTransport{direct, proxied}, Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("图片重定向次数过多")
		}
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// URLs can carry signed query parameters. Keep them out of errors.
		if e, ok := err.(*url.Error); ok {
			err = e.Err
		}
		return nil, fmt.Errorf("下载图片失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("下载图片 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取图片失败: %w", err)
	}
	return validateImage(raw)
}

func decodeImageBase64(value string) ([]byte, error) {
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if raw, err := encoding.DecodeString(value); err == nil {
			return raw, nil
		}
	}
	return nil, fmt.Errorf("无效 Base64")
}

func validateImage(raw []byte) ([]byte, error) {
	if len(raw) == 0 || len(raw) > maxImageBytes {
		return nil, fmt.Errorf("图片大小必须在 1 字节到 %d MB 之间", maxImageBytes>>20)
	}
	if _, ok := map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true}[http.DetectContentType(raw)]; !ok {
		return nil, fmt.Errorf("不支持的图片格式")
	}
	return raw, nil
}
