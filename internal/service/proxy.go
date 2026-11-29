package service

import (
	"fmt"
	"net/http"
	"strings"
	"sync"

	"claude2api/internal/config"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

type ProxyRoundTripper struct {
	hc    tlsclient.HttpClient
	ws    tlsclient.HttpClient
	mu    sync.Mutex
	proxy string
}

func NewProxyRoundTripper() *ProxyRoundTripper { return &ProxyRoundTripper{} }

func proxyClient(proxy string, websocket bool) (tlsclient.HttpClient, error) {
	options := []tlsclient.HttpClientOption{tlsclient.WithClientProfile(profiles.Chrome_146), tlsclient.WithProxyUrl(proxy), tlsclient.WithNotFollowRedirects(), tlsclient.WithTimeoutSeconds(3600)}
	if websocket {
		options = append(options, tlsclient.WithForceHttp1(), tlsclient.WithTimeoutSeconds(0))
	}
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), options...)
	if err != nil {
		return nil, fmt.Errorf("invalid outbound proxy configuration")
	}
	client.SetCookieJar(nil)
	return client, nil
}

func (p *ProxyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	p.mu.Lock()
	proxy := config.Get().Proxy
	if p.hc == nil || proxy != p.proxy {
		hc, err := proxyClient(proxy, false)
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		ws, err := proxyClient(proxy, true)
		if err != nil {
			hc.CloseIdleConnections()
			p.mu.Unlock()
			return nil, err
		}
		// Replace clients instead of mutating the transport used by active SSE.
		if p.hc != nil {
			p.hc.CloseIdleConnections()
			p.ws.CloseIdleConnections()
		}
		p.hc, p.ws, p.proxy = hc, ws, proxy
	}
	client := p.hc
	if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		client = p.ws
	}
	p.mu.Unlock()
	fr, err := fhttp.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), req.Body)
	if err != nil {
		return nil, err
	}
	for k, values := range req.Header {
		for _, value := range values {
			fr.Header.Add(k, value)
		}
	}
	fr.Host, fr.ContentLength = req.Host, req.ContentLength
	resp, err := doUpstream(client, fr)
	if err != nil {
		return nil, err
	}
	h := http.Header{}
	for k, values := range resp.Header {
		for _, value := range values {
			h.Add(k, value)
		}
	}
	return &http.Response{Status: resp.Status, StatusCode: resp.StatusCode, Proto: resp.Proto,
		ProtoMajor: resp.ProtoMajor, ProtoMinor: resp.ProtoMinor, Header: h, Body: resp.Body,
		ContentLength: resp.ContentLength, Request: req}, nil
}
