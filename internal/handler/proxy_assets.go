package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

type mirrorAssetTransport struct{ base http.RoundTripper }

// Public hashed bundles are available on both official asset origins. A stale
// CDN miss may be retried once there; never retry authenticated APIs, mutations,
// model generation or arbitrary URLs, and never turn a missing bundle into HTML.
func (t mirrorAssetTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	pc, _ := r.Context().Value(ctxKey{}).(*proxyCtx)
	if err != nil || (resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusForbidden) || pc == nil || !pc.publicAsset || !publicMirrorAsset(r) {
		return resp, err
	}
	alternate := r.Clone(r.Context())
	if r.URL.Host == assetsHost && strings.HasPrefix(r.URL.Path, "/claude-ai/v2/assets/") {
		alternate.URL.Host, alternate.Host = "assets.claude.ai", "assets.claude.ai"
	} else if resp.StatusCode == http.StatusNotFound && r.URL.Host == upstreamHost && strings.HasPrefix(r.URL.Path, "/i18n/s/") {
		// Same fallback as the current web client: older backend builds expose
		// full-key catalogs rather than the short-key /s/ variant.
		alternate.URL.Path = strings.Replace(r.URL.Path, "/i18n/s/", "/i18n/", 1)
		alternate.URL.RawPath, alternate.URL.RawQuery = "", ""
	} else {
		return resp, nil
	}
	alternate.Header.Del("Cookie")
	alternate.Header.Del("Authorization")
	alternate.Header.Del("X-Api-Key")
	retry, retryErr := t.base.RoundTrip(alternate)
	ct := ""
	if retry != nil {
		ct = strings.ToLower(retry.Header.Get("Content-Type"))
	}
	validType := strings.Contains(ct, "javascript") || strings.Contains(ct, "text/css") || strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "font/") || strings.Contains(ct, "application/wasm")
	if publicCatalogPath.MatchString(r.URL.Path) {
		validType = strings.Contains(ct, "application/json")
	}
	if retryErr == nil && retry != nil && retry.StatusCode >= 200 && retry.StatusCode < 300 && validType {
		if publicCatalogPath.MatchString(r.URL.Path) && r.Method != http.MethodHead && !shortCatalogResponse(retry) {
			retry.Body.Close()
			return resp, nil
		}
		resp.Body.Close()
		return retry, nil
	}
	if retry != nil && retry.Body != nil {
		retry.Body.Close()
	}
	return resp, nil
}

var fullCatalogKey = regexp.MustCompile(`^[A-Za-z0-9+/]{10}$`)

// The web client's fallback adds unambiguous six-character aliases. A server
// fallback must perform the same conversion or newer bundles miss translations.
func shortCatalogResponse(resp *http.Response) bool {
	if decodeProxyBody(resp) != nil {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRewriteBody+1))
	if err != nil || len(data) > maxRewriteBody {
		return false
	}
	var catalog map[string]json.RawMessage
	if json.Unmarshal(data, &catalog) != nil || catalog == nil {
		return false
	}
	aliases := map[string]string{}
	for key := range catalog {
		if fullCatalogKey.MatchString(key) {
			short := key[:6]
			if _, exists := aliases[short]; exists {
				aliases[short] = ""
			} else {
				aliases[short] = key
			}
		}
	}
	for short, key := range aliases {
		if _, exists := catalog[short]; !exists && key != "" {
			catalog[short] = catalog[key]
		}
	}
	data, err = json.Marshal(catalog)
	if err != nil {
		return false
	}
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.ContentLength = int64(len(data))
	resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
	resp.Header.Del("ETag")
	resp.Header.Del("Content-MD5")
	resp.Header.Set("Cache-Control", "no-store")
	return true
}
