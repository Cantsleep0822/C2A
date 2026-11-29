// Package tunnel manages an optional outbound Cloudflare Tunnel connector.
package tunnel

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

const MetricsAddress = "127.0.0.1:20241"

// Options contains deployment secrets; never log or serialize this value.
type Options struct {
	token    string
	binary   string
	Protocol string
}

func (o Options) Enabled() bool { return o.token != "" }

// Configured is deliberately cheap: readiness probes must not reread secrets.
func Configured() bool {
	return strings.TrimSpace(os.Getenv("CLOUDFLARE_TUNNEL_TOKEN")) != "" ||
		strings.TrimSpace(os.Getenv("CLOUDFLARE_TUNNEL_TOKEN_FILE")) != ""
}

// FromEnvironment validates deployment settings before any service is started.
// An empty configuration preserves direct Render/local deployment behavior.
func FromEnvironment() (Options, error) {
	var o Options
	o.token = strings.TrimSpace(os.Getenv("CLOUDFLARE_TUNNEL_TOKEN"))
	file := strings.TrimSpace(os.Getenv("CLOUDFLARE_TUNNEL_TOKEN_FILE"))
	if o.token != "" && file != "" {
		return o, fmt.Errorf("set only one of CLOUDFLARE_TUNNEL_TOKEN and CLOUDFLARE_TUNNEL_TOKEN_FILE")
	}
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return o, fmt.Errorf("cannot open CLOUDFLARE_TUNNEL_TOKEN_FILE")
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return o, fmt.Errorf("CLOUDFLARE_TUNNEL_TOKEN_FILE must be a regular file")
		}
		data, err := io.ReadAll(io.LimitReader(f, 16385))
		if err != nil || len(data) > 16384 {
			return o, fmt.Errorf("cannot read tunnel token (maximum 16 KiB)")
		}
		o.token = strings.TrimSpace(string(data))
		if o.token == "" {
			return o, fmt.Errorf("CLOUDFLARE_TUNNEL_TOKEN_FILE is empty")
		}
	}
	if !o.Enabled() {
		return o, nil
	}
	if len(o.token) > 16384 || strings.ContainsAny(o.token, " \t\r\n\x00") {
		return o, fmt.Errorf("invalid tunnel token; supply only the token, not the installation command")
	}
	o.Protocol = strings.ToLower(strings.TrimSpace(os.Getenv("CLOUDFLARE_TUNNEL_PROTOCOL")))
	if o.Protocol == "" {
		o.Protocol = "http2"
	}
	switch o.Protocol {
	case "http2", "quic", "auto":
	default:
		return o, fmt.Errorf("CLOUDFLARE_TUNNEL_PROTOCOL must be http2, quic or auto")
	}
	o.binary = strings.TrimSpace(os.Getenv("CLOUDFLARED_BIN"))
	if o.binary == "" {
		o.binary = "cloudflared"
	}
	path, err := exec.LookPath(o.binary)
	if err != nil {
		return o, fmt.Errorf("cloudflared executable not found; use the project Docker image or set CLOUDFLARED_BIN")
	}
	o.binary = path
	return o, nil
}
