// RouteKeyFactory 的单元测试：验证正式字段、旧格式回退与优先级。
package platformio

import (
	"testing"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/stretchr/testify/require"
)

// TestExtractRouteComponentsPrecedence 验证 ACCOUNT_ID_KEYS / SCOPE_KEYS 的优先级。
func TestExtractRouteComponentsPrecedence(t *testing.T) {
	// 全部候选键都存在时，按声明顺序取第一个非空值。
	accountID, scope := ExtractRouteComponents(map[string]any{
		"platform_io_account_id": " pid-account ",
		"account_id":             "acc",
		"self_id":                "self",
		"bot_account":            "bot",
		"platform_io_scope":      "pid-scope",
		"route_scope":            "route",
		"adapter_scope":          "adapter",
		"connection_id":          "conn",
	})
	require.Equal(t, "pid-account", accountID)
	require.Equal(t, "pid-scope", scope)

	// account_id 优先于 self_id；route_scope 优先于 connection_id。
	accountID, scope = ExtractRouteComponents(map[string]any{
		"account_id":    " acc ",
		"self_id":       "self",
		"route_scope":   "r",
		"connection_id": "c",
	})
	require.Equal(t, "acc", accountID)
	require.Equal(t, "r", scope)

	// 最后一级候选键兜底。
	accountID, scope = ExtractRouteComponents(map[string]any{
		"bot_account":   " bot ",
		"connection_id": " c ",
	})
	require.Equal(t, "bot", accountID)
	require.Equal(t, "c", scope)

	// 空字典与空值均返回空串。
	accountID, scope = ExtractRouteComponents(nil)
	require.Empty(t, accountID)
	require.Empty(t, scope)
	accountID, scope = ExtractRouteComponents(map[string]any{"account_id": "   ", "self_id": nil})
	require.Empty(t, accountID)
	require.Empty(t, scope)
}

// TestRouteKeyFactoryFromMessageDictFormal 验证新格式（顶层 account_id/scope）。
func TestRouteKeyFactoryFromMessageDictFormal(t *testing.T) {
	key, err := RouteKeyFactory{}.FromMessageDict(map[string]any{
		"platform":   " QQ ",
		"account_id": " bot-1 ",
		"scope":      " scope-1 ",
	}, nil)
	require.NoError(t, err)
	require.Equal(t, RouteKey{Platform: "qq", AccountID: "bot-1", Scope: "scope-1"}, key)

	// 顶层 account_id 存在时视为新格式，不再回退旧字段。
	key, err = RouteKeyFactory{}.FromMessageDict(map[string]any{
		"platform":   "qq",
		"account_id": "formal",
		"self_id":    "legacy",
		"message_info": map[string]any{
			"self_id": "legacy-info",
		},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, "formal", key.AccountID)

	// 正式字段类型不合法时直接报错，不被旧字段静默覆盖。
	_, err = RouteKeyFactory{}.FromMessageDict(map[string]any{
		"platform":   "qq",
		"account_id": 123,
	}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "account_id")

	// 缺少 platform 时报错。
	_, err = RouteKeyFactory{}.FromMessageDict(map[string]any{"account_id": "a"}, nil)
	require.Error(t, err)
	_, err = RouteKeyFactory{}.FromMessageDict(nil, nil)
	require.Error(t, err)
}

// TestRouteKeyFactoryFromMessageDictLegacy 验证旧格式的逐级回退：
// 消息顶层 → message_info → additional_config → legacyMetadata。
func TestRouteKeyFactoryFromMessageDictLegacy(t *testing.T) {
	key, err := RouteKeyFactory{}.FromMessageDict(map[string]any{
		"platform": "qq",
		"self_id":  " top-self ",
		"message_info": map[string]any{
			"self_id": "info-self",
			"additional_config": map[string]any{
				"account_id":  "cfg-account",
				"route_scope": "cfg-scope",
			},
		},
	}, map[string]any{
		"account_id":    "legacy-account",
		"connection_id": "legacy-conn",
	})
	require.NoError(t, err)
	require.Equal(t, "top-self", key.AccountID) // 消息顶层旧字段优先
	require.Equal(t, "cfg-scope", key.Scope)    // additional_config 优先于 legacyMetadata

	// 顶层与 message_info 都没有时回退 additional_config。
	key, err = RouteKeyFactory{}.FromMessageDict(map[string]any{
		"platform": "qq",
		"message_info": map[string]any{
			"additional_config": map[string]any{"platform_io_account_id": "cfg"},
		},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, "cfg", key.AccountID)

	// 全部缺失时回退 legacyMetadata。
	key, err = RouteKeyFactory{}.FromMessageDict(map[string]any{"platform": "qq"},
		map[string]any{"self_id": "meta"})
	require.NoError(t, err)
	require.Equal(t, "meta", key.AccountID)

	// 完全没有归属字段时只保留平台。
	key, err = RouteKeyFactory{}.FromMessageDict(map[string]any{"platform": "qq"}, nil)
	require.NoError(t, err)
	require.Equal(t, RouteKey{Platform: "qq"}, key)
}

// TestRouteKeyFactoryFromSessionMessage 验证从 SessionMessage 提取路由键。
func TestRouteKeyFactoryFromSessionMessage(t *testing.T) {
	account := " bot-1 "
	scope := " scope-1 "
	msg := &datamodel.SessionMessage{
		Platform:  "QQ",
		MessageID: "m-1",
		AccountID: &account,
		Scope:     &scope,
	}
	key, err := RouteKeyFactory{}.FromSessionMessage(msg)
	require.NoError(t, err)
	require.Equal(t, RouteKey{Platform: "qq", AccountID: "bot-1", Scope: "scope-1"}, key)

	// 顶层 AccountID 缺失时回退 message_info.additional_config。
	msg = &datamodel.SessionMessage{
		Platform:  "qq",
		MessageID: "m-2",
		MessageInfo: datamodel.MessageInfo{
			AdditionalConfig: map[string]any{
				"account_id":    "cfg-acc",
				"connection_id": "cfg-conn",
			},
		},
	}
	key, err = RouteKeyFactory{}.FromSessionMessage(msg)
	require.NoError(t, err)
	require.Equal(t, "cfg-acc", key.AccountID)
	require.Equal(t, "cfg-conn", key.Scope)

	// nil 消息报错。
	_, err = RouteKeyFactory{}.FromSessionMessage(nil)
	require.Error(t, err)
}

// TestRouteKeyFactoryFromPlatform 验证显式参数优先于 metadata 提取结果。
func TestRouteKeyFactoryFromPlatform(t *testing.T) {
	key, err := RouteKeyFactory{}.FromPlatform("QQ", "", "", map[string]any{
		"account_id":  "meta-acc",
		"route_scope": "meta-scope",
	})
	require.NoError(t, err)
	require.Equal(t, RouteKey{Platform: "qq", AccountID: "meta-acc", Scope: "meta-scope"}, key)

	key, err = RouteKeyFactory{}.FromPlatform("qq", "explicit-acc", "explicit-scope", map[string]any{
		"account_id":  "meta-acc",
		"route_scope": "meta-scope",
	})
	require.NoError(t, err)
	require.Equal(t, "explicit-acc", key.AccountID)
	require.Equal(t, "explicit-scope", key.Scope)
}
