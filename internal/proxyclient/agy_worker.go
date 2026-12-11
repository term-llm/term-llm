package proxyclient

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strconv"
)

const agyDarwinSandbox = `(version 1)
(allow default)
(deny network-outbound)
; The MCP bridge is loopback. Seatbelt remote ip accepts only localhost or * as host.
; Allow the system DNS resolver socket so hostname proxy origins can resolve.
(allow network-outbound (literal "/private/var/run/mDNSResponder"))
(allow network-outbound (remote ip "localhost:*"))
(allow network-outbound (remote ip "*:%d"))
; The SSH marker selects file storage; enforce the Keychain boundary even if agy ignores it.
(deny process-exec (literal "/usr/bin/security"))
(deny file-read* file-write* (regex #"(^|/)Keychains(/|$)"))
(deny mach-lookup (global-name "com.apple.securityd") (global-name "com.apple.securityd.xpc") (global-name "com.apple.SecurityServer") (global-name "com.apple.security.agent"))`

// workerSandbox allows the upstream CONNECT port, never interpolating its URL
// (which contains a secret) or any user-supplied text into the sandbox profile.
func (p AgyNativeProxy) workerSandbox() (string, error) {
	u, err := url.Parse(p.ProxyURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("invalid Antigravity proxy origin")
	}
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return "", errors.New("invalid Antigravity proxy port")
		}
	}
	return fmt.Sprintf(agyDarwinSandbox, port), nil
}

// WorkerInvocation applies the mandatory macOS sandbox to bound ACP commands.
func (p AgyNativeProxy) WorkerInvocation(binary string, args []string) (string, []string, error) {
	if runtime.GOOS != "darwin" {
		return binary, args, nil
	}
	profile, err := p.workerSandbox()
	if err != nil {
		return "", nil, err
	}
	return "/usr/bin/sandbox-exec", append([]string{"-p", profile, binary}, args...), nil
}

// CheckWorkerVersion runs agy --version under the same isolation as the worker.
func (p AgyNativeProxy) CheckWorkerVersion(ctx context.Context, binary, dir string, env []string) error {
	command, args, err := p.WorkerInvocation(binary, []string{"--version"})
	if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		return checkAgyNativeVersion(ctx, command, args, dir, env, 13, "1.5.13 on macOS")
	}
	return checkAgyNativeVersion(ctx, command, args, dir, env, 12, AgyNativeMinimumVersion)
}
