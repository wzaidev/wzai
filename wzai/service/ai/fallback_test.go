package serviceai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callRecorder 按顺序记录各家供应商被调用的次数与先后。
type callRecorder struct {
	mu    sync.Mutex
	order []string
}

func (r *callRecorder) record(name string) {
	r.mu.Lock()
	r.order = append(r.order, name)
	r.mu.Unlock()
}

func (r *callRecorder) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.order...)
}

// newFallbackProvider 造一个假供应商：按 name 记录调用，按 fail 决定是否
// 返回 500，成功时返回 text。
func newFallbackProvider(rec *callRecorder, name, text string, fail bool) *fakeProvider {
	return &fakeProvider{handler: func(w http.ResponseWriter, _ map[string]any) {
		rec.record(name)
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("provider " + name + " is down"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"` + text + `"}}]}`))
	}}
}

// TestFallbackChainTriesNextProviderOnFailure 确认：首选供应商失败（网络错误
// 或非 200）时，服务必须按回退链顺序尝试下一家，最终结果来自成功的那家。
func TestFallbackChainTriesNextProviderOnFailure(t *testing.T) {
	cases := []struct {
		name string
		// firstFailMode 描述首选供应商如何失败。
		firstFailMode string
	}{
		{name: "首选供应商返回 500", firstFailMode: "http500"},
		{name: "首选供应商连接不上", firstFailMode: "network"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &callRecorder{}

			// 第一家：失败。
			var firstURL string
			if tc.firstFailMode == "network" {
				// 指向一个已经关闭的服务：连接必然失败。
				dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				firstURL = dead.URL
				dead.Close()
			} else {
				srv := httptest.NewServer(newFallbackProvider(rec, "first", "first", true))
				defer srv.Close()
				firstURL = srv.URL
			}

			// 第二家：也失败。
			secondSrv := httptest.NewServer(newFallbackProvider(rec, "second", "second", true))
			defer secondSrv.Close()

			// 第三家：成功。
			thirdSrv := httptest.NewServer(newFallbackProvider(rec, "third", "from-third", false))
			defer thirdSrv.Close()

			svc := New()
			first, err := svc.CreateInstance("first", "p", "m", "key", firstURL)
			require.NoError(t, err)
			_, err = svc.CreateInstance("second", "p", "m", "key", secondSrv.URL)
			require.NoError(t, err)
			_, err = svc.CreateInstance("third", "p", "m", "key", thirdSrv.URL)
			require.NoError(t, err)
			svc.SetFallbackChain([]string{"second", "third"})

			resp, err := svc.Complete(context.Background(), first, CompleteOptions{
				Messages: []ChatMessage{{Role: "user", Content: "hi"}},
			})
			require.NoError(t, err, "有一家供应商成功时不应报错")
			require.NotNil(t, resp)

			// 尝试顺序必须是：首选 → 回退链顺序。
			calls := rec.calls()
			if tc.firstFailMode == "network" {
				// 连接失败时首选供应商根本没拿到请求，只有后两家有记录。
				assert.Equal(t, []string{"second", "third"}, calls)
			} else {
				assert.Equal(t, []string{"first", "second", "third"}, calls)
			}

			// 最终结果必须来自成功的那家。
			assert.Equal(t, "from-third", resp.Text)
		})
	}
}

// TestFallbackChainStopsAfterSuccess 确认：一旦某家供应商成功，后面的供应商
// 绝不能再被调用（不能白白消耗额度）。
func TestFallbackChainStopsAfterSuccess(t *testing.T) {
	cases := []struct {
		name string
		// firstFails 决定首选供应商是否失败。
		firstFails bool
		// wantCalls 是期望的调用顺序。
		wantCalls []string
		// wantText 是期望的最终文本。
		wantText string
	}{
		{
			name:       "首选供应商成功",
			firstFails: false,
			wantCalls:  []string{"first"},
			wantText:   "from-first",
		},
		{
			name:       "第二家成功",
			firstFails: true,
			wantCalls:  []string{"first", "second"},
			wantText:   "from-second",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &callRecorder{}

			firstSrv := httptest.NewServer(newFallbackProvider(rec, "first", "from-first", tc.firstFails))
			defer firstSrv.Close()
			secondSrv := httptest.NewServer(newFallbackProvider(rec, "second", "from-second", false))
			defer secondSrv.Close()
			thirdSrv := httptest.NewServer(newFallbackProvider(rec, "third", "from-third", false))
			defer thirdSrv.Close()

			svc := New()
			first, err := svc.CreateInstance("first", "p", "m", "key", firstSrv.URL)
			require.NoError(t, err)
			_, err = svc.CreateInstance("second", "p", "m", "key", secondSrv.URL)
			require.NoError(t, err)
			_, err = svc.CreateInstance("third", "p", "m", "key", thirdSrv.URL)
			require.NoError(t, err)
			svc.SetFallbackChain([]string{"second", "third"})

			resp, err := svc.Complete(context.Background(), first, CompleteOptions{
				Messages: []ChatMessage{{Role: "user", Content: "hi"}},
			})
			require.NoError(t, err)
			require.NotNil(t, resp)

			// 成功之后必须停手：第三家永远不该被调用。
			calls := rec.calls()
			assert.Equal(t, tc.wantCalls, calls, "调用顺序必须与预期一致")
			assert.Equal(t, len(tc.wantCalls), len(calls), "成功后不能再调用后续供应商")
			assert.Equal(t, tc.wantText, resp.Text)
		})
	}
}
