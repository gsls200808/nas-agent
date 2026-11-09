// Package ed2k 是纯 Go 的 eD2k 下载客户端，供「转存」功能下载 ed2k:// 文件链接。
// 通过 eD2k 服务器找源，再与 eMule 兼容客户端连接、排队并按 180KB 分块下载。
package ed2k

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Link 一个 ed2k 文件链接
type Link struct {
	Name    string   // 文件名
	Size    int64    // 文件字节数
	Hash    [16]byte // MD4 根哈希
	Sources []string // 链接里直接携带的源，形如 ip:port
}

// ParseFileLink 解析 ed2k 文件链接。
// 服务器链接（|server| / |serverlist|）不是可下载的文件，返回明确错误。
func ParseFileLink(s string) (*Link, error) {
	s = strings.TrimSpace(s)
	if len(s) < 7 || !strings.EqualFold(s[:7], "ed2k://") {
		return nil, fmt.Errorf("不是 ed2k 链接")
	}
	// ed2k://|file|名称|大小|哈希|/  ，按 | 切分后下标 0 为空串
	parts := strings.Split(s[7:], "|")
	if len(parts) < 5 {
		return nil, fmt.Errorf("ed2k 链接格式不完整")
	}
	kind := strings.ToLower(strings.TrimSpace(parts[1]))
	switch kind {
	case "server", "serverlist":
		return nil, fmt.Errorf("这是 eD2k 服务器链接，不是文件链接")
	case "file":
	default:
		return nil, fmt.Errorf("不支持的 ed2k 链接类型: %s", parts[1])
	}

	rawName := parts[2]
	name := rawName
	if unescaped, err := url.PathUnescape(rawName); err == nil && unescaped != "" {
		name = unescaped
	}
	// 只保留文件名部分，防止链接里的路径穿越到暂存目录之外
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSpace(name)

	size, err := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
	if err != nil || size <= 0 {
		return nil, fmt.Errorf("ed2k 链接中的文件大小无效: %s", parts[3])
	}
	if size > 4<<30 {
		return nil, fmt.Errorf("暂不支持超过 4GB 的 ed2k 文件（%d 字节）", size)
	}

	hashText := strings.TrimSpace(parts[4])
	raw, err := hex.DecodeString(hashText)
	if err != nil || len(raw) != 16 {
		return nil, fmt.Errorf("ed2k 链接中的文件哈希无效: %s", hashText)
	}
	var hash [16]byte
	copy(hash[:], raw)

	if name == "" {
		name = hashText
	}

	link := &Link{Name: name, Size: size, Hash: hash}
	// 链接尾部可能带 |s=ip:port| 或 |/|sources,ip:port,...|/
	for _, token := range parts[5:] {
		token = strings.TrimSpace(token)
		switch {
		case strings.HasPrefix(strings.ToLower(token), "sources,"):
			for _, item := range strings.Split(token[len("sources,"):], ",") {
				if addr := validSourceAddr(item); addr != "" {
					link.Sources = append(link.Sources, addr)
				}
			}
		case strings.HasPrefix(strings.ToLower(token), "s="):
			if addr := validSourceAddr(token[2:]); addr != "" {
				link.Sources = append(link.Sources, addr)
			}
		}
	}
	return link, nil
}

// validSourceAddr 校验并规范化 ip:port
func validSourceAddr(s string) string {
	s = strings.TrimSpace(s)
	host, portText, err := net.SplitHostPort(s)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	port, err := strconv.Atoi(portText)
	if ip == nil || err != nil || port <= 0 || port > 65535 {
		return ""
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(port))
}
