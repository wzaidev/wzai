// 本文件对应 Python 版 src/files/network.py：
// 回源地址校验（只允许无可凭据的 HTTP(S)）、公网地址限制、大小限制与内容类型嗅探。
package files

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// validateDownloadURL 校验回源地址，对应 Python 版 validate_url：
// 命中可信来源时跳过公网 IP 检查；否则解析主机并要求所有地址都是公网地址。
func validateDownloadURL(raw string, trustedOrigins []string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%w: 回源地址无法解析", ErrDenied)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%w: 回源只接受 HTTP(S) 地址", ErrDenied)
	}
	if parsed.Host == "" || parsed.User != nil {
		return fmt.Errorf("%w: 回源地址不能包含凭据或缺少主机", ErrDenied)
	}
	origin := strings.ToLower(parsed.Scheme + "://" + parsed.Host)
	for _, trusted := range trustedOrigins {
		if strings.TrimRight(strings.ToLower(strings.TrimSpace(trusted)), "/") == origin {
			return nil
		}
	}
	host := parsed.Hostname()
	if address, parseErr := netip.ParseAddr(host); parseErr == nil {
		if !isPublicAddress(address) {
			return fmt.Errorf("%w: 回源地址禁止访问内网地址（如确需请配置可信来源）", ErrDenied)
		}
		return nil
	}
	addresses, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("回源主机解析失败: %w", err)
	}
	for _, ip := range addresses {
		address, ok := netip.AddrFromSlice(ip)
		if !ok || !isPublicAddress(address) {
			return fmt.Errorf("%w: 回源地址解析到非公网 IP", ErrDenied)
		}
	}
	return nil
}

// isPublicAddress 判断地址是否为公网单播地址，对应 Python 版 public_address。
func isPublicAddress(address netip.Addr) bool {
	if address.Is4In6() {
		address = address.Unmap()
	}
	if !address.IsValid() || !address.IsGlobalUnicast() {
		return false
	}
	return !address.IsPrivate() &&
		!address.IsLoopback() &&
		!address.IsMulticast() &&
		!address.IsLinkLocalUnicast() &&
		!address.IsLinkLocalMulticast() &&
		!address.IsInterfaceLocalMulticast()
}

// fetch 下载回源内容并做大小限制与内容类型嗅探，
// 对应 Python 版 download_chunks（Go 版一次性读取，便于哈希与原子落盘）。
func (s *Service) fetch(ctx context.Context, rawURL string, limit int64) ([]byte, string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("构造回源请求失败: %w", err)
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, "", fmt.Errorf("回源请求失败: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, "", fmt.Errorf("回源下载失败: HTTP %d", response.StatusCode)
	}
	if response.ContentLength > limit {
		return nil, "", fmt.Errorf("%w: 回源文件超过大小限制", ErrFileTooLarge)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, "", fmt.Errorf("读取回源内容失败: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, "", fmt.Errorf("%w: 回源文件超过大小限制", ErrFileTooLarge)
	}
	contentType := strings.TrimSpace(response.Header.Get("Content-Type"))
	if contentType == "" || strings.HasPrefix(contentType, "application/octet-stream") {
		sniff := len(data)
		if sniff > 512 {
			sniff = 512
		}
		contentType = http.DetectContentType(data[:sniff])
	}
	return data, contentType, nil
}
