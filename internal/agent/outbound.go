package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	neturl "net/url"
	"strings"
	"time"
)

var (
	// ErrInvalidOutboundURL indicates the configured upstream URL failed scheme/host/userinfo validation.
	ErrInvalidOutboundURL = errors.New("上游地址无效")
	// ErrOutboundBlocked indicates the outbound target resolved to a blocked IP range (loopback/private/link-local/etc.).
	ErrOutboundBlocked = errors.New("上游地址被安全策略拦截（禁止访问回环、内网或链路本地地址）")
	// ErrOutboundRedirectBlocked indicates an upstream HTTP redirect was rejected by security policy.
	ErrOutboundRedirectBlocked = errors.New("上游重定向已被安全策略拦截")
)

var extraBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "This host on this network" (RFC 1122)
	netip.MustParsePrefix("100.64.0.0/10"),  // Shared Address Space / CGNAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF Protocol Assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // Benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // Reserved for future use
	netip.MustParsePrefix("100::/64"),       // IPv6 discard-only
	netip.MustParsePrefix("64:ff9b::/96"),   // IPv4/IPv6 translation (RFC 6052)
	netip.MustParsePrefix("64:ff9b:1::/48"), // Local-use IPv4/IPv6 translation
}

// isAllowedOutboundIP reports whether addr is safe to dial for outbound LLM requests.
// By default it rejects unspecified, loopback, link-local (169.254.0.0/16, fe80::/10),
// multicast, private (RFC 1918 / RFC 4193), CGNAT, and reserved addresses.
// When allowLoopback is true, only loopback addresses (127.0.0.0/8, ::1) are additionally permitted.
func isAllowedOutboundIP(addr netip.Addr, allowLoopback bool) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return allowLoopback
	}
	if addr.IsUnspecified() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsPrivate() ||
		!addr.IsGlobalUnicast() {
		return false
	}
	for _, p := range extraBlockedPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

func isLocalhostName(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

// ValidateOutboundURL validates an outbound LLM base URL against SSRF policy.
func (e *Engine) ValidateOutboundURL(raw string) (*neturl.URL, error) {
	return e.validateOutboundURL(raw)
}

// validateOutboundURL validates an outbound LLM base URL before constructing any request.
// It requires an http or https scheme, rejects opaque URLs and embedded userinfo,
// and blocks literal private/link-local/loopback IPs (unless loopback is explicitly opted in).
func (e *Engine) validateOutboundURL(raw string) (*neturl.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: 接口地址为空", ErrInvalidOutboundURL)
	}
	u, err := neturl.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: URL 格式不合法", ErrInvalidOutboundURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: 仅支持 http 或 https 协议", ErrInvalidOutboundURL)
	}
	if u.Opaque != "" {
		return nil, fmt.Errorf("%w: 不允许不透明 URL", ErrInvalidOutboundURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: 不允许在地址中嵌入用户信息", ErrInvalidOutboundURL)
	}
	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: 缺少主机名", ErrInvalidOutboundURL)
	}
	allowLoopback := e != nil && e.allowLoopback.Load()
	if ip, err := netip.ParseAddr(host); err == nil {
		if !isAllowedOutboundIP(ip, allowLoopback) {
			return nil, ErrOutboundBlocked
		}
		return u, nil
	}
	if !allowLoopback && isLocalhostName(host) {
		return nil, ErrOutboundBlocked
	}
	return u, nil
}

// validateRuntimeOutboundURL applies the outbound URL policy to both runtimes:
// the direct engine's HTTP client and the Pi RPC runtime, where the Pi child
// process dials the provider described by BaseURL. An empty BaseURL is allowed
// for Pi because a hand-authored models.json may define the provider instead.
func (e *Engine) validateRuntimeOutboundURL(raw string, piRuntime bool) error {
	if piRuntime && strings.TrimSpace(raw) == "" {
		return nil
	}
	_, err := e.validateOutboundURL(raw)
	return err
}

// safeDialContext resolves hostnames at dial time and verifies every resolved IP
// against isAllowedOutboundIP before dialing the validated IP directly, preventing DNS rebinding.
func (e *Engine) safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: 目标地址格式无效", ErrInvalidOutboundURL)
	}
	allowLoopback := e != nil && e.allowLoopback.Load()
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		if !isAllowedOutboundIP(ip, allowLoopback) {
			return nil, ErrOutboundBlocked
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
	}

	if !allowLoopback && isLocalhostName(host) {
		return nil, ErrOutboundBlocked
	}

	lookup := net.DefaultResolver.LookupNetIP
	if e != nil && e.lookupIP != nil {
		lookup = e.lookupIP
	}
	ips, err := lookup(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("无法解析上游主机地址")
	}
	for _, ip := range ips {
		if !isAllowedOutboundIP(ip, allowLoopback) {
			return nil, ErrOutboundBlocked
		}
	}
	var lastErr error
	for _, ip := range ips {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("连接上游失败")
}

// sanitizeURLForLog strips userinfo, query parameters, and fragments from a URL string.
func sanitizeURLForLog(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil {
		if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
			return raw[:idx]
		}
		return raw
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

// redactSecrets replaces any non-empty secret (raw or URL-escaped) with [REDACTED].
func redactSecrets(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, "[REDACTED]")
		if esc := neturl.QueryEscape(s); esc != "" && esc != s {
			out = strings.ReplaceAll(out, esc, "[REDACTED]")
		}
	}
	return out
}

// sanitizeOutboundError ensures transport errors (especially *url.Error) never reflect
// query parameters, embedded credentials, or API keys to callers.
func sanitizeOutboundError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrOutboundBlocked) {
		return ErrOutboundBlocked
	}
	if errors.Is(err, ErrOutboundRedirectBlocked) {
		return ErrOutboundRedirectBlocked
	}
	if errors.Is(err, ErrInvalidOutboundURL) {
		return errors.New(redactSecrets(err.Error(), secrets...))
	}
	var ue *neturl.Error
	if errors.As(err, &ue) {
		if ue.Err != nil {
			if errors.Is(ue.Err, ErrOutboundBlocked) {
				return ErrOutboundBlocked
			}
			if errors.Is(ue.Err, ErrOutboundRedirectBlocked) {
				return ErrOutboundRedirectBlocked
			}
			if errors.Is(ue.Err, context.DeadlineExceeded) {
				return errors.New("连接上游超时")
			}
			if errors.Is(ue.Err, context.Canceled) {
				return errors.New("请求已取消")
			}
			cleanURL := sanitizeURLForLog(ue.URL)
			inner := redactSecrets(ue.Err.Error(), secrets...)
			if cleanURL != "" {
				return fmt.Errorf("上游请求失败 (%s): %s", redactSecrets(cleanURL, secrets...), inner)
			}
			return fmt.Errorf("上游请求失败: %s", inner)
		}
		return errors.New("上游请求失败")
	}
	msg := err.Error()
	if idx := strings.Index(msg, "?key="); idx >= 0 {
		msg = msg[:idx]
	}
	return errors.New(redactSecrets(msg, secrets...))
}
