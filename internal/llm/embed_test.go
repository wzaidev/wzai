package llm

// 嵌入接口（embeddings）的回归测试（openai.go）。
//
// 两个容易出事的点：
//  1. 响应里的 data 数组**不保证按输入顺序排列**（每条带 index）——
//     忽略 index 会把 A 文本的向量挂到 B 文本上，静默错位。
//  2. 返回的向量条数可能少于输入条数 —— 调用方按位置取就会越界。

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/config"
)

// TestOpenAIEmbedHonorsIndex 验证按响应里的 index 归位。
func TestOpenAIEmbedHonorsIndex(t *testing.T) {
	// 故意让第二条排在前面，并带上 index。
	body := `{"data":[{"index":1,"embedding":[9.0]},{"index":0,"embedding":[1.0]}]}`
	srv, _ := captureServer(t, http.StatusOK, body)
	client := NewOpenAIClient(baseProvider("emb", srv.URL))

	vecs, err := client.Embed([]string{"a", "b"})
	require.NoError(t, err)
	require.Len(t, vecs, 2)
	assert.InDelta(t, 1.0, float64(vecs[0][0]), 1e-6, "第 0 条应是 a 的向量")
	assert.InDelta(t, 9.0, float64(vecs[1][0]), 1e-6, "第 1 条应是 b 的向量")
}

// TestOpenAIEmbedWithoutIndexUsesOrder 验证不返回 index 时按出现顺序。
func TestOpenAIEmbedWithoutIndexUsesOrder(t *testing.T) {
	body := `{"data":[{"embedding":[1.0]},{"embedding":[9.0]}]}`
	srv, _ := captureServer(t, http.StatusOK, body)
	client := NewOpenAIClient(baseProvider("emb", srv.URL))

	vecs, err := client.Embed([]string{"a", "b"})
	require.NoError(t, err)
	require.Len(t, vecs, 2)
	assert.InDelta(t, 1.0, float64(vecs[0][0]), 1e-6)
	assert.InDelta(t, 9.0, float64(vecs[1][0]), 1e-6)
}

// TestOpenAIEmbedCountMismatch 验证向量条数不足时报错而不是给出错位结果。
func TestOpenAIEmbedCountMismatch(t *testing.T) {
	body := `{"data":[{"index":0,"embedding":[1.0]}]}`
	srv, _ := captureServer(t, http.StatusOK, body)
	client := NewOpenAIClient(baseProvider("emb", srv.URL))

	vecs, err := client.Embed([]string{"a", "b"})
	require.Error(t, err, "少返回一条时必须报错")
	assert.Nil(t, vecs)
	assert.Contains(t, err.Error(), "数量不匹配")
}

// TestOpenAIEmbedEmptyData 验证空 data 数组报错。
func TestOpenAIEmbedEmptyData(t *testing.T) {
	srv, _ := captureServer(t, http.StatusOK, `{"data":[]}`)
	client := NewOpenAIClient(baseProvider("emb", srv.URL))

	_, err := client.Embed([]string{"a"})
	require.Error(t, err)
}

// TestOpenAIEmbedSingleText 验证单条输入。
func TestOpenAIEmbedSingleText(t *testing.T) {
	srv, _ := captureServer(t, http.StatusOK, `{"data":[{"embedding":[0.5]}]}`)
	client := NewOpenAIClient(baseProvider("emb", srv.URL))

	vecs, err := client.Embed([]string{"a"})
	require.NoError(t, err)
	require.Len(t, vecs, 1)
	require.Len(t, vecs[0], 1)
	assert.InDelta(t, 0.5, float64(vecs[0][0]), 1e-6)
}

// TestOpenAIEmbedProviderUnchanged 确认改动没有影响提供方配置读取。
func TestOpenAIEmbedProviderUnchanged(t *testing.T) {
	p := baseProvider("emb", "http://example.invalid")
	p.AuthType = config.AuthQuery
	client := NewOpenAIClient(p)
	assert.Equal(t, "emb", client.provider.Name)
}
