package sandbox

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
)

// resolveTCPAddr 由测试注入覆盖（生产恒 net.ResolveTCPAddr）。
var resolveTCPAddr = net.ResolveTCPAddr

// AllowlistProxy 是宿主内嵌的出网白名单代理（票 07）：受限 bash 子进程经
// HTTP(S)_PROXY 指向它，所有出网请求先过 NetworkPolicy 域名白名单判定。
//
// fail-closed：策略为 nil（校验器不可用）或校验出错时一律拒绝，绝不退化为
// 全放行（用户拍板 2026-12-30）。
type AllowlistProxy struct {
	policy NetworkPolicy

	mu      sync.Mutex
	ln      net.Listener
	srv     *http.Server
	stopped bool
}

// NewAllowlistProxy builds a proxy enforcing the given policy. A nil policy
// fails closed: every request is denied.
func NewAllowlistProxy(policy NetworkPolicy) *AllowlistProxy {
	return &AllowlistProxy{policy: policy}
}

// Start starts the proxy on a random local port and returns its host:port
// address, ready to be embedded into HTTP(S)_PROXY env values.
func (p *AllowlistProxy) Start() (string, error) {
	if p == nil {
		return "", fmt.Errorf("sandbox: proxy not initialised")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln != nil {
		return p.ln.Addr().String(), nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("sandbox: proxy listen: %w", err)
	}
	p.ln = ln
	p.srv = &http.Server{Handler: http.HandlerFunc(p.serveHTTP)}
	go func() { _ = p.srv.Serve(ln) }()
	return ln.Addr().String(), nil
}

// Close stops the proxy and releases its listener.
func (p *AllowlistProxy) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.srv == nil {
		return
	}
	p.stopped = true
	_ = p.srv.Close()
}

// Addr reports the listening address after Start ("" before).
func (p *AllowlistProxy) Addr() string {
	if p == nil || p.ln == nil {
		return ""
	}
	return p.ln.Addr().String()
}

// checkHost validates a target host against the policy. Fail-closed: a nil
// policy or an unexpected validation error denies the host.
func (p *AllowlistProxy) checkHost(host string) error {
	if p == nil || p.policy == nil {
		return fmt.Errorf("%w: proxy policy unavailable", ErrDomainDenied)
	}
	return p.policy.Validate(host)
}

func (p *AllowlistProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}

	// Plain HTTP 经代理时请求 URI 是绝对形式，Host 即目标域。
	host := hostnameOnly(r.Host)
	if err := p.checkHost(host); err != nil {
		denyProxyRequest(w, err)
		return
	}

	// 票 17 / #5：每次拨号时对解析出的 IP 做白名单复核（与 CONNECT 面
	// dialValidated 同口径），防止白名单域名被 rebinding 解析到内网。
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return p.dialValidated(addr)
		},
	}
	outURL := *r.URL
	outURL.Scheme = "http" // 服务端请求的 URL 无 scheme，统一按明文 HTTP 转发
	if outURL.Host == "" {
		outURL.Host = r.Host
	}
	outReq, err := http.NewRequest(r.Method, outURL.String(), r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	outReq.Header = r.Header.Clone()
	outReq.Host = r.Host
	out, err := (&http.Client{Transport: transport}).Do(outReq)
	if err != nil {
		// 上游不可达：502 + 原因，不伪造成功。
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintln(w, err)
		return
	}
	defer out.Body.Close()
	for k, vv := range out.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(out.StatusCode)
	_, _ = io.Copy(w, out.Body)
}

// serveConnect handles HTTPS tunneling: the CONNECT authority is validated
// against the policy before any connection to the target is attempted.
func (p *AllowlistProxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	host := hostnameOnly(r.Host)
	if err := p.checkHost(host); err != nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	// 票 08 / GB-205：解析出的 IP 复核（DNS rebinding 防护）——域名过白名
	// 单后，实际连接的目标 IP 也要过同一策略，落内网/loopback 即拒。
	target, err := p.dialValidated(r.Host)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = target.Close()
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	client, _, err := hijacker.Hijack()
	if err != nil {
		_ = target.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = target.Close()
		return
	}
	go pipeBytes(target, client)
	go pipeBytes(client, target)
}

func pipeBytes(dst, src net.Conn) {
	defer dst.Close()
	_, _ = io.Copy(dst, src)
}

// dialValidated 解析 host:port 并在建立连接前对解析出的 IP 做策略复核
// （票 08 / GB-205）：解析地址经 NetworkPolicy 的 resolved-address 复核，
// 未过则拒绝建立隧道。policy 支持 ValidateResolvedAddress（DomainAllowList）
// 时生效；其余策略退化为仅域名判定（调用前已过 checkHost）。
func (p *AllowlistProxy) dialValidated(hostport string) (net.Conn, error) {
	if p == nil || p.policy == nil {
		return net.Dial("tcp", hostport)
	}
	if ra, ok := p.policy.(interface {
		ValidateResolvedAddress(host, addr string) error
	}); ok {
		addr, err := resolveTCPAddr("tcp", hostport)
		if err != nil {
			return nil, fmt.Errorf("sandbox: resolve %s: %w", hostport, err)
		}
		if err := ra.ValidateResolvedAddress(hostnameOnly(hostport), addr.String()); err != nil {
			return nil, err
		}
	}
	return net.Dial("tcp", hostport)
}

// denyProxyRequest 回写带可诊断原因的 403。
func denyProxyRequest(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Sandbox-Denied", "domain-denied")
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, "sandbox: %v\n", err)
}

// hostnameOnly strips port / authority from a host header value.
func hostnameOnly(host string) string {
	host = strings.TrimSpace(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.Trim(host, "[]")
}
