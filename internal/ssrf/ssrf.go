// Package ssrf 提供出站 URL 校验与防 DNS 重绑定的安全 HTTP 客户端构造。
//
// 默认仅允许 https:// 公网单播地址；永久禁止云元数据与链路本地地址（即使管理员白名单包含它们也不放行）；
// 私有网段与回环地址仅在管理员显式配置的 allowedPrivate CIDR 内放行，且此时允许使用 http://。
package ssrf

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrInvalidURL 表示出站 URL 不符合格式或协议约束。
	ErrInvalidURL = errors.New("ssrf: invalid url")
	// ErrBlockedHost 表示目标主机名或 IP 地址被安全策略禁止。
	ErrBlockedHost = errors.New("ssrf: blocked host or ip")
	// ErrRedirectBlocked 表示禁止跟随 HTTP 重定向。
	ErrRedirectBlocked = errors.New("ssrf: http redirect is not allowed")
)

var (
	cgnatPrefix        = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix      = netip.MustParsePrefix("0.0.0.0/8")
	awsIMDSv6Prefix    = netip.MustParsePrefix("fd00:ec2::254/128")
	aliMetadataPrefix  = netip.MustParsePrefix("100.100.100.200/32")
	broadcastV4Prefix  = netip.MustParsePrefix("255.255.255.255/32")
	docTestNet1        = netip.MustParsePrefix("192.0.2.0/24")
	docTestNet2        = netip.MustParsePrefix("198.51.100.0/24")
	docTestNet3        = netip.MustParsePrefix("203.0.113.0/24")
	docTestNet6        = netip.MustParsePrefix("2001:db8::/32")
	benchmarkPrefix    = netip.MustParsePrefix("198.18.0.0/15")
	futureUsePrefix    = netip.MustParsePrefix("240.0.0.0/4")
	ietfProtoPrefix    = netip.MustParsePrefix("192.0.0.0/24")
	discardV6Prefix    = netip.MustParsePrefix("100::/64")
)

// blockedHostnames 是永久拉黑的元数据主机名。
var blockedHostnames = []string{
	"metadata.google.internal",
	"metadata.goog",
	"metadata",
}

// Resolver 是 DNS 解析接口，便于单元测试注入自定义解析器测试 DNS 重绑定与多 IP 场景。
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// ParseCIDRs 将字符串列表解析为 netip.Prefix 切片；任何非法 CIDR 返回错误。
func ParseCIDRs(cidrs []string) ([]netip.Prefix, error) {
	if len(cidrs) == 0 {
		return nil, nil
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		// 兼容单个 IP 字符串写法（如 127.0.0.1）。
		if addr, err := netip.ParseAddr(s); err == nil {
			addr = addr.Unmap()
			bits := 128
			if addr.Is4() {
				bits = 32
			}
			out = append(out, netip.PrefixFrom(addr, bits))
			continue
		}
		return nil, fmt.Errorf("ssrf: invalid CIDR %q", raw)
	}
	return out, nil
}

// ValidateURL 校验出站 URL 合法性与静态安全策略。
//
// 规则：
// - 拒绝空白、userinfo（user:pass@）、fragment（#）、非 http/https 协议；
// - 永久拉黑云元数据主机名与链路本地/云元数据 IP（含 IPv4-mapped IPv6）；
// - 当 hostname 为 IP 字面量时直接校验证书/网段规则；当 scheme 为 http 时必须 allowHTTPForAllowedPrivate=true 且存在 allowedPrivate。
func ValidateURL(raw string, allowedPrivate []netip.Prefix, allowHTTPForAllowedPrivate bool) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("%w: empty or padded url", ErrInvalidURL)
	}
	if strings.ContainsAny(raw, "\r\n\t ") {
		return nil, fmt.Errorf("%w: url contains control characters or spaces", ErrInvalidURL)
	}
	if strings.Contains(raw, "#") {
		return nil, fmt.Errorf("%w: fragment is not allowed", ErrInvalidURL)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo is not allowed", ErrInvalidURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, u.Scheme)
	}
	u.Scheme = scheme

	host := u.Hostname()
	if host == "" {
		return nil, fmt.Errorf("%w: host is required", ErrInvalidURL)
	}
	if p := u.Port(); p != "" {
		portNum, err := strconv.Atoi(p)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, fmt.Errorf("%w: invalid port %q", ErrInvalidURL, p)
		}
	}
	if isBlockedHostname(host) {
		return nil, fmt.Errorf("%w: hostname %q is permanently blocked", ErrBlockedHost, host)
	}
	if scheme == "http" && (!allowHTTPForAllowedPrivate || len(allowedPrivate) == 0) {
		return nil, fmt.Errorf("%w: http scheme is only allowed for administrator-allowlisted private endpoints", ErrBlockedHost)
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		if err := ValidateAddr(ip, scheme, allowedPrivate, allowHTTPForAllowedPrivate); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// ValidateAddr 校验单个解析出的 IP 地址是否符合策略。
func ValidateAddr(ip netip.Addr, scheme string, allowedPrivate []netip.Prefix, allowHTTPForAllowedPrivate bool) error {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return fmt.Errorf("%w: invalid ip", ErrBlockedHost)
	}
	if isPermanentlyBlockedAddr(ip) {
		return fmt.Errorf("%w: address %s is permanently blocked", ErrBlockedHost, ip)
	}
	inAllowed := matchesAnyPrefix(ip, allowedPrivate)
	if isPrivateOrLoopback(ip) {
		if !inAllowed {
			return fmt.Errorf("%w: private or loopback address %s is not allowlisted", ErrBlockedHost, ip)
		}
		if scheme == "http" && !allowHTTPForAllowedPrivate {
			return fmt.Errorf("%w: http is disabled for private address %s", ErrBlockedHost, ip)
		}
		return nil
	}
	// 非全球单播或特殊保留网段（如基准测试网段/文档网段/协议保留段）除非在 allowlist 且明确放行，否则拒绝。
	if !ip.IsGlobalUnicast() || isNonPublicReserved(ip) {
		if !inAllowed {
			return fmt.Errorf("%w: non-public address %s is blocked", ErrBlockedHost, ip)
		}
		return nil
	}
	// 公网单播地址默认强制 HTTPS，不放行明文 HTTP。
	if scheme == "http" && !(allowHTTPForAllowedPrivate && inAllowed) {
		return fmt.Errorf("%w: http is not allowed for public address %s", ErrBlockedHost, ip)
	}
	return nil
}

func isBlockedHostname(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	for _, blocked := range blockedHostnames {
		if h == blocked || strings.HasSuffix(h, "."+blocked) {
			return true
		}
	}
	return false
}

// isPermanentlyBlockedAddr 检查云元数据与链路本地等永久拉黑网段（任何 allowlist 均不可放行）。
func isPermanentlyBlockedAddr(ip netip.Addr) bool {
	return ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsUnspecified() ||
		thisNetPrefix.Contains(ip) ||
		awsIMDSv6Prefix.Contains(ip) ||
		aliMetadataPrefix.Contains(ip) ||
		broadcastV4Prefix.Contains(ip)
}

func isPrivateOrLoopback(ip netip.Addr) bool {
	return ip.IsLoopback() || ip.IsPrivate() || cgnatPrefix.Contains(ip)
}

func isNonPublicReserved(ip netip.Addr) bool {
	return docTestNet1.Contains(ip) ||
		docTestNet2.Contains(ip) ||
		docTestNet3.Contains(ip) ||
		docTestNet6.Contains(ip) ||
		benchmarkPrefix.Contains(ip) ||
		futureUsePrefix.Contains(ip) ||
		ietfProtoPrefix.Contains(ip) ||
		discardV6Prefix.Contains(ip)
}

func matchesAnyPrefix(ip netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientOptions 配置安全 HTTP 客户端与 Transport。
type ClientOptions struct {
	AllowedPrivate             []netip.Prefix
	AllowHTTPForAllowedPrivate bool
	Resolver                   Resolver
	DialTimeout                time.Duration
	TLSHandshakeTimeout        time.Duration
	ResponseHeaderTimeout      time.Duration
	// TLSClientConfig 可在测试中注入自定义 RootCAs；生产默认为空（使用系统 CA）。
	TLSClientConfig *tls.Config
}

type schemeCtxKey struct{}

// NewTransport 构造内置防 SSRF 与防 DNS 重绑定 DialContext 的 http.RoundTripper。
//
// 每次建连均通过 Resolver 解析目标主机的全部 IP 并逐一校验；校验全部通过后直接拨号已校验的 ip:port 字面量，
// 同时保留原始主机名用于 TLS SNI 与证书校验，且禁用代理环境变量。
func NewTransport(opts ClientOptions) http.RoundTripper {
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	tlsTimeout := opts.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = 10 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	var tlsCfg *tls.Config
	if opts.TLSClientConfig != nil {
		tlsCfg = opts.TLSClientConfig.Clone()
	}

	base := &http.Transport{
		Proxy:                 nil, // 禁止读取 HTTP_PROXY 等环境变量绕过出口校验
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			scheme, _ := ctx.Value(schemeCtxKey{}).(string)
			if scheme == "" {
				scheme = "https"
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
			}
			if isBlockedHostname(host) {
				return nil, fmt.Errorf("%w: hostname %q is permanently blocked", ErrBlockedHost, host)
			}

			var ips []netip.Addr
			if ip, err := netip.ParseAddr(host); err == nil {
				ips = []netip.Addr{ip}
			} else {
				resolved, err := resolver.LookupNetIP(ctx, "ip", host)
				if err != nil {
					return nil, err
				}
				ips = resolved
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("%w: host %q resolved to no addresses", ErrBlockedHost, host)
			}

			// 校验解析出的全部 IP：只要存在任意一个被禁止的 IP，即整次拒绝，防止双栈/多记录绕过。
			validated := make([]netip.Addr, 0, len(ips))
			for _, ip := range ips {
				unmapped := ip.Unmap()
				if err := ValidateAddr(unmapped, scheme, opts.AllowedPrivate, opts.AllowHTTPForAllowedPrivate); err != nil {
					return nil, err
				}
				validated = append(validated, unmapped)
			}

			// 仅拨号已经校验过的 ip:port 字面量，杜绝 TOCTOU DNS 重绑定。
			var lastErr error
			for _, ip := range validated {
				target := net.JoinHostPort(ip.String(), port)
				conn, err := dialer.DialContext(ctx, network, target)
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}

	return &safeRoundTripper{
		base:                       base,
		allowedPrivate:             append([]netip.Prefix(nil), opts.AllowedPrivate...),
		allowHTTPForAllowedPrivate: opts.AllowHTTPForAllowedPrivate,
	}
}

type safeRoundTripper struct {
	base                       *http.Transport
	allowedPrivate             []netip.Prefix
	allowHTTPForAllowedPrivate bool
}

func (s *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("%w: nil request", ErrInvalidURL)
	}
	u, err := ValidateURL(req.URL.String(), s.allowedPrivate, s.allowHTTPForAllowedPrivate)
	if err != nil {
		return nil, err
	}
	ctx := context.WithValue(req.Context(), schemeCtxKey{}, u.Scheme)
	return s.base.RoundTrip(req.WithContext(ctx))
}

// CloseIdleConnections 关闭底层空闲连接。
func (s *safeRoundTripper) CloseIdleConnections() {
	s.base.CloseIdleConnections()
}

// NewClient 构造绑定了防 SSRF Transport 并禁止 HTTP 重定向的安全 http.Client。
func NewClient(opts ClientOptions) *http.Client {
	return &http.Client{
		Transport: NewTransport(opts),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
