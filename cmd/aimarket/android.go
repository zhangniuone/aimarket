//go:build android

package main

import (
	"context"
	"net"
	"os"
	"strings"
	"time"
)

// 安卓没有 resolv.conf，也不允许程序读取网卡列表。外壳把当前网络信息写入
// AIMARKET_NET 指定的文件（每行 dns 地址 或 ip 地址），切换网络时更新。
func netInfo(kind string) (out []string) {
	b, _ := os.ReadFile(os.Getenv("AIMARKET_NET"))
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), kind+" "); ok && net.ParseIP(v) != nil {
			out = append(out, v)
		}
	}
	return
}

func init() {
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		var last error = &net.DNSError{Err: "no network", IsTemporary: true}
		for _, server := range netInfo("dns") {
			d := net.Dialer{Timeout: 5 * time.Second}
			c, err := d.DialContext(ctx, network, net.JoinHostPort(server, "53"))
			if err == nil {
				return c, nil
			}
			last = err
		}
		return nil, last
	}}
	platformAddresses = func() (out []string) {
		for _, v := range netInfo("ip") {
			if ip := net.ParseIP(v); ip.To4() != nil && ip.IsPrivate() {
				out = append(out, v)
			}
		}
		return
	}
}
