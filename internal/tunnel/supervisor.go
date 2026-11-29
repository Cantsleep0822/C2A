package tunnel

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const stopTimeout = 12 * time.Second

// Start launches cloudflared after the HTTP listener is bound. The returned stop
// function waits for the child to be reaped and its temporary secret removed.
func Start(o Options) (stop func(), err error) {
	if !o.Enabled() {
		return func() {}, nil
	}
	dir, err := os.MkdirTemp("", "claude2api-tunnel-")
	if err != nil {
		return nil, fmt.Errorf("cannot create private tunnel credential directory")
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(o.token), 0600); err != nil {
		cleanup()
		return nil, fmt.Errorf("cannot write private tunnel credential file")
	}
	// Credentials never appear in process arguments or the child's environment.
	// cloudflared's own warning/error output remains available in platform logs.
	start := func() (*exec.Cmd, error) {
		cmd := exec.Command(o.binary, "tunnel", "--no-autoupdate", "--protocol", o.Protocol,
			"--metrics", MetricsAddress, "--loglevel", "warn", "--grace-period", "10s",
			"run", "--token-file", tokenFile)
		cmd.Env = connectorEnvironment()
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd, cmd.Start()
	}
	cmd, err := start()
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("cannot start cloudflared executable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cleanup()
		delay := time.Second
		for {
			if cmd != nil {
				started := time.Now()
				exited := make(chan error, 1)
				go func(child *exec.Cmd) { exited <- child.Wait() }(cmd)
				select {
				case <-ctx.Done():
					// Linux containers receive SIGTERM. Platforms without signals
					// (native Windows) fall back to terminating the child.
					if cmd.Process.Signal(syscall.SIGTERM) != nil {
						_ = cmd.Process.Kill()
					}
					timer := time.NewTimer(stopTimeout)
					select {
					case <-exited:
						timer.Stop()
					case <-timer.C:
						_ = cmd.Process.Kill()
						<-exited
					}
					return
				case <-exited:
					if time.Since(started) >= time.Minute {
						delay = time.Second
					}
					slog.Warn("[隧道] cloudflared 已退出，将重新启动", "exit_code", cmd.ProcessState.ExitCode(), "retry_in", delay)
				}
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if ctx.Err() != nil {
				return
			}
			var startErr error
			cmd, startErr = start()
			if startErr != nil {
				cmd = nil
				slog.Warn("[隧道] cloudflared 重启失败，将退避重试", "retry_in", min(delay*2, 30*time.Second))
			}
			delay = min(delay*2, 30*time.Second)
		}
	}()
	slog.Info("[隧道] cloudflared 已启动；连接状态见后台连接诊断", "protocol", o.Protocol)
	return func() { cancel(); <-done }, nil
}

func connectorEnvironment() []string {
	// Do not propagate the database, admin, upstream or tunnel credentials, or
	// unrelated TUNNEL_* settings that could override this connector's flags.
	var env []string
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		switch strings.ToUpper(key) {
		case "PATH", "HOME", "USERPROFILE", "SYSTEMROOT", "WINDIR", "TEMP", "TMP", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR":
			env = append(env, value)
		}
	}
	// Leave headroom for the gateway on small instances. cloudflared is a
	// separate Go runtime and should not inherit the gateway's memory budget.
	return append(env, "GOMEMLIMIT=64MiB", "GOGC=50")
}
