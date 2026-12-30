package api

import (
	"fmt"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
)

// settingsNetworkAllowDomains 提取 settings.Sandbox.Network.AllowDomains（票
// 07：settings Sandbox 段从「声明未消费」变为真实配置面），去空白、去空项。
func settingsNetworkAllowDomains(settings *config.Settings) []string {
	if settings == nil || settings.Sandbox == nil || settings.Sandbox.Network == nil {
		return nil
	}
	var out []string
	for _, d := range settings.Sandbox.Network.AllowDomains {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// sandboxNetworkProxy 是受限会话的出网白名单代理运行态（票 07）：宿主内嵌
// 代理 + 其白名单策略，Runtime.Close 时停止。nil = 未接线（沙箱关闭或未配
// 域名白名单，bash 子进程环境不注入代理）。
type sandboxNetworkProxy struct {
	proxy  *sandbox.AllowlistProxy
	policy *sandbox.DomainAllowList
	addr   string
}

// startSandboxNetworkProxy 启动宿主内嵌白名单代理并把域名白名单（opts +
// settings 两来源合并）灌入其策略。代理监听失败返回错误——由调用方决定
// fail-closed 处理（不注入代理 = 子进程直连能力保留给默认本地白名单，域
// 名白名单不生效即视为配置错误）。
func startSandboxNetworkProxy(domains []string) (*sandboxNetworkProxy, error) {
	if len(domains) == 0 {
		return nil, nil
	}
	policy := sandbox.NewDomainAllowList(domains...)
	proxy := sandbox.NewAllowlistProxy(policy)
	addr, err := proxy.Start()
	if err != nil {
		return nil, fmt.Errorf("sandbox: start network allowlist proxy: %w", err)
	}
	return &sandboxNetworkProxy{proxy: proxy, policy: policy, addr: addr}, nil
}

// stop 释放代理监听。
func (p *sandboxNetworkProxy) stop() {
	if p == nil || p.proxy == nil {
		return
	}
	p.proxy.Close()
}

