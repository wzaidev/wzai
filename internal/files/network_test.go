// 本文件覆盖回源地址校验（对应 Python 版 network.validate_url）。
package files

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestValidateDownloadURL 验证协议、凭据与内网地址限制。
func TestValidateDownloadURL(t *testing.T) {
	require.Error(t, validateDownloadURL("ftp://example.com/a", nil), "非 HTTP(S) 协议应被拒绝")
	require.Error(t, validateDownloadURL("http://user:pass@example.com/a", nil), "带凭据的地址应被拒绝")
	require.Error(t, validateDownloadURL("http://127.0.0.1:8000/a", nil), "未授权内网地址应被拒绝")
	require.Error(t, validateDownloadURL("http://192.168.1.1/a", nil), "私网地址应被拒绝")
	require.NoError(t, validateDownloadURL("http://127.0.0.1:8000/a",
		[]string{"http://127.0.0.1:8000"}), "可信来源应放行")
	require.NoError(t, validateDownloadURL("https://8.8.8.8/a", nil), "公网 IP 地址应放行")
}
