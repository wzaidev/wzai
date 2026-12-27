package platformio

import (
	"fmt"
	"strings"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
)

// 日志器。
var log = logger.Get("platform_io")

// RouteKeyFactory 统一构造 RouteKey 的工厂。
//
// 对应 Python：route_key_factory.py 的 RouteKeyFactory。
//
// 消息顶层 account_id 和可选 scope 是正式归属字段；暂时兼容旧消息的别名
// 及 additional_config / route_metadata（下个版本移除）。
type RouteKeyFactory struct{}

// AccountIDKeys 是按优先级排列的账号 ID 候选键名。
//
// 对应 Python：RouteKeyFactory.ACCOUNT_ID_KEYS。
var AccountIDKeys = []string{
	"platform_io_account_id",
	"account_id",
	"self_id",
	"bot_account",
}

// ScopeKeys 是按优先级排列的路由作用域候选键名。
//
// 对应 Python：RouteKeyFactory.SCOPE_KEYS。
var ScopeKeys = []string{
	"platform_io_scope",
	"route_scope",
	"adapter_scope",
	"connection_id",
}

// FromPlatform 根据平台名和可选 metadata 构造 RouteKey。
//
// 对应 Python：RouteKeyFactory.from_platform。显式传入的 account_id / scope
// 优先；为空时回退到 metadata 提取结果。
func (RouteKeyFactory) FromPlatform(platform string, accountID, scope string, metadata map[string]any) (RouteKey, error) {
	extractedAccountID, extractedScope := ExtractRouteComponents(metadata)
	accountID = strings.TrimSpace(accountID)
	scope = strings.TrimSpace(scope)
	if accountID == "" {
		accountID = extractedAccountID
	}
	if scope == "" {
		scope = extractedScope
	}
	return NormalizeRouteKey(platform, accountID, scope)
}

// FromMessageDict 从消息字典中提取 RouteKey。
//
// 对应 Python：RouteKeyFactory.from_message_dict。
//
// 正式格式要求消息字典带顶层 platform 与顶层 account_id；若缺少顶层
// account_id，则按旧格式依次从消息顶层、message_info、message_info.
// additional_config、legacy_metadata 提取，并记录一条迁移告警。
//
// 当消息字典缺少有效 platform 时返回错误。
func (RouteKeyFactory) FromMessageDict(messageDict map[string]any, legacyMetadata map[string]any) (RouteKey, error) {
	if messageDict == nil {
		return RouteKey{}, fmt.Errorf("消息字典缺少有效的 platform 字段，无法构造 RouteKey")
	}
	platform := strings.TrimSpace(asString(messageDict["platform"]))
	if platform == "" {
		return RouteKey{}, fmt.Errorf("消息字典缺少有效的 platform 字段，无法构造 RouteKey")
	}

	messageInfo, _ := messageDict["message_info"].(map[string]any)
	var additionalConfig map[string]any
	if messageInfo != nil {
		if raw, ok := messageInfo["additional_config"].(map[string]any); ok {
			additionalConfig = raw
		}
	}

	// 正式字段：account_id 存在即视为新格式，且不再被旧字段静默覆盖。
	if raw, ok := messageDict["account_id"]; ok {
		accountID, err := formalRouteValue(raw, "account_id")
		if err != nil {
			return RouteKey{}, err
		}
		scope, err := formalRouteValue(messageDict["scope"], "scope")
		if err != nil {
			return RouteKey{}, err
		}
		return NormalizeRouteKey(platform, accountID, scope)
	}

	// 暂时兼容旧消息归属字段；下个版本移除，适配器必须迁移到顶层 account_id/scope。
	explicitAccountID, explicitScope := ExtractRouteComponents(messageDict)
	messageInfoAccountID, messageInfoScope := ExtractRouteComponents(messageInfo)
	metadataAccountID, metadataScope := ExtractRouteComponents(additionalConfig)
	routeAccountID, routeScope := ExtractRouteComponents(legacyMetadata)
	log.Warnf("消息使用旧版路由归属格式，请及时更新适配器，迁移到消息顶层 account_id/scope: platform=%s, message_id=%s",
		platform, asString(messageDict["message_id"]))

	accountID := firstNonEmpty(explicitAccountID, messageInfoAccountID, metadataAccountID, routeAccountID)
	scope := firstNonEmpty(explicitScope, messageInfoScope, metadataScope, routeScope)
	return NormalizeRouteKey(platform, accountID, scope)
}

// FromSessionMessage 从 SessionMessage 中提取 RouteKey。
//
// 对应 Python：RouteKeyFactory.from_session_message。消息顶层 account_id
// 存在时直接使用；否则回退到 message_info.additional_config 提取。
func (RouteKeyFactory) FromSessionMessage(message *datamodel.SessionMessage) (RouteKey, error) {
	if message == nil {
		return RouteKey{}, fmt.Errorf("会话消息为空，无法构造 RouteKey")
	}
	if message.AccountID != nil {
		scope := ""
		if message.Scope != nil {
			scope = *message.Scope
		}
		return NormalizeRouteKey(message.Platform, *message.AccountID, scope)
	}
	return RouteKeyFactory{}.FromMessageDict(map[string]any{
		"platform":   message.Platform,
		"message_id": message.MessageID,
		"message_info": map[string]any{
			"additional_config": message.MessageInfo.AdditionalConfig,
		},
	}, nil)
}

// ExtractRouteComponents 从任意字典中提取 account_id 与 scope。
//
// 对应 Python：RouteKeyFactory.extract_components。
func ExtractRouteComponents(mapping map[string]any) (accountID string, scope string) {
	if len(mapping) == 0 {
		return "", ""
	}
	return pickString(mapping, AccountIDKeys), pickString(mapping, ScopeKeys)
}

// pickString 按优先级从字典里挑选第一个有效字符串。
//
// 对应 Python：RouteKeyFactory._pick_string。
func pickString(mapping map[string]any, keys []string) string {
	for _, key := range keys {
		value, ok := mapping[key]
		if !ok || value == nil {
			continue
		}
		normalized := strings.TrimSpace(asString(value))
		if normalized != "" {
			return normalized
		}
	}
	return ""
}

// formalRouteValue 读取正式归属字段：只接受字符串或 nil。
//
// 对应 Python：RouteKeyFactory._formal_value。正式字段不接受被旧字段
// 静默覆盖，因此类型不合法时直接报错。
func formalRouteValue(value any, name string) (string, error) {
	if value == nil {
		return "", nil
	}
	typed, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("消息 %s 必须是字符串或 None", name)
	}
	return strings.TrimSpace(typed), nil
}

// asString 把任意值转换为字符串表示（近似 Python str()）。
func asString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case float64:
		// 避免出现 1.000000 之类的浮点尾巴。
		return trimFloat(typed)
	case float32:
		return trimFloat(float64(typed))
	default:
		return fmt.Sprint(typed)
	}
}

// trimFloat 输出尽量接近 Python str(float) 的整数值形式。
func trimFloat(value float64) string {
	if value == float64(int64(value)) {
		return fmt.Sprintf("%d", int64(value))
	}
	return fmt.Sprintf("%v", value)
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
