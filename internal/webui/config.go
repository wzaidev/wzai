package webui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/maibot/maibot/internal/config"
	"github.com/maibot/maibot/internal/llm"
)

// registerConfigRoutes 注册配置读取、补丁更新与 schema 路由。
func registerConfigRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/config", a.handleConfigGet)
	g.PATCH("/config", a.handleConfigPatch)
	g.PUT("/config", a.handleConfigPatch)
	g.GET("/config/schema", a.handleConfigSchema)
}

// handleConfigGet 返回当前 bot_config.toml 的 TOML 键视图。
//
// 支持 ?section=bot 只返回某个顶层配置段。
func (a *api) handleConfigGet(c *gin.Context) {
	if a.deps.Config == nil {
		notImplemented503(c, "配置管理器")
		return
	}
	cfg := a.deps.Config.Config()
	if cfg == nil {
		loaded, err := a.deps.Config.Reload()
		if err != nil {
			jsonError(c, http.StatusInternalServerError, "config_unavailable", "加载配置失败: "+err.Error())
			return
		}
		cfg = loaded
	}
	view := structToMap(reflect.ValueOf(cfg))
	if section := strings.TrimSpace(c.Query("section")); section != "" {
		m, _ := view.(map[string]any)
		sub, ok := m[section]
		if !ok {
			jsonError(c, http.StatusNotFound, "not_found", "配置段不存在: "+section)
			return
		}
		c.JSON(http.StatusOK, gin.H{"section": section, "config": sub})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"config":  view,
		"version": config.ConfigVersion,
		"path":    a.deps.Config.BotPath(),
	})
}

// handleConfigPatch 按点号路径深度修改配置并保存。
//
// 请求体支持三种形式：
//
//	{"path": "bot.nickname", "value": "新名字"}
//	{"patches": {"bot.nickname": "新名字", "chat.max_context_size": 40}}
//	{"bot.nickname": "新名字"}
func (a *api) handleConfigPatch(c *gin.Context) {
	if a.deps.Config == nil {
		notImplemented503(c, "配置管理器")
		return
	}
	var body map[string]any
	if err := c.ShouldBindJSON(&body); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "请求体必须是 JSON 对象")
		return
	}
	patches := make(map[string]any)
	if rawPatches, ok := body["patches"].(map[string]any); ok {
		for k, v := range rawPatches {
			patches[k] = v
		}
	}
	if path, ok := body["path"].(string); ok && strings.TrimSpace(path) != "" {
		patches[strings.TrimSpace(path)] = body["value"]
	}
	if len(patches) == 0 {
		// 视为扁平的 "a.b.c": value 形式。
		for k, v := range body {
			if k == "path" || k == "value" || k == "patches" {
				continue
			}
			patches[k] = v
		}
	}
	if len(patches) == 0 {
		jsonError(c, http.StatusBadRequest, "bad_request", "没有可应用的配置补丁")
		return
	}

	cfg := a.deps.Config.Config()
	if cfg == nil {
		loaded, err := a.deps.Config.Reload()
		if err != nil {
			jsonError(c, http.StatusInternalServerError, "config_unavailable", "加载配置失败: "+err.Error())
			return
		}
		cfg = loaded
	}

	applied := make([]string, 0, len(patches))
	for path, value := range patches {
		if err := setConfigValue(cfg, path, value); err != nil {
			jsonError(c, http.StatusBadRequest, "invalid_patch", fmt.Sprintf("配置项 %s 更新失败: %v", path, err))
			return
		}
		applied = append(applied, path)
	}
	if err := a.deps.Config.Save(cfg); err != nil {
		jsonError(c, http.StatusInternalServerError, "save_failed", "保存配置失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"applied": applied,
		"config":  structToMap(reflect.ValueOf(cfg)),
	})
}

// handleConfigSchema 反射输出配置结构（顶层段 + 字段名 + 类型）。
func (a *api) handleConfigSchema(c *gin.Context) {
	cfgType := reflect.TypeOf(config.Config{})
	sections := make([]gin.H, 0, cfgType.NumField())
	for i := 0; i < cfgType.NumField(); i++ {
		field := cfgType.Field(i)
		if field.PkgPath != "" {
			continue
		}
		name := tomlName(field)
		fields := make([]gin.H, 0)
		if field.Type.Kind() == reflect.Struct {
			for j := 0; j < field.Type.NumField(); j++ {
				sub := field.Type.Field(j)
				if sub.PkgPath != "" {
					continue
				}
				fields = append(fields, gin.H{
					"name": tomlName(sub),
					"type": typeName(sub.Type),
				})
			}
		}
		sections = append(sections, gin.H{
			"name":   name,
			"type":   typeName(field.Type),
			"fields": fields,
		})
	}
	c.JSON(http.StatusOK, gin.H{"sections": sections, "version": config.ConfigVersion})
}

// ---------------------------------------------------------------------------
// 反射工具
// ---------------------------------------------------------------------------

// tomlName 返回结构体字段的 TOML 名称。
func tomlName(field reflect.StructField) string {
	if tag := field.Tag.Get("toml"); tag != "" {
		if idx := strings.IndexByte(tag, ','); idx >= 0 {
			tag = tag[:idx]
		}
		if tag != "" && tag != "-" {
			return tag
		}
	}
	return strings.ToLower(field.Name)
}

// typeName 返回便于前端展示的类型名。
func typeName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Ptr:
		return "*" + typeName(t.Elem())
	case reflect.Slice, reflect.Array:
		return "[]" + typeName(t.Elem())
	case reflect.Map:
		return "map[" + typeName(t.Key()) + "]" + typeName(t.Elem())
	case reflect.Struct:
		return t.Name()
	default:
		return t.Kind().String()
	}
}

// structToMap 按 TOML 标签把结构体转换为嵌套 map（供前端展示 / 编辑）。
func structToMap(v reflect.Value) any {
	for v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		out := make(map[string]any, v.NumField())
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue
			}
			name := tomlName(field)
			if name == "-" {
				continue
			}
			out[name] = structToMap(v.Field(i))
		}
		return out
	case reflect.Slice, reflect.Array:
		out := make([]any, 0, v.Len())
		for i := 0; i < v.Len(); i++ {
			out = append(out, structToMap(v.Index(i)))
		}
		return out
	case reflect.Map:
		out := make(map[string]any, v.Len())
		iter := v.MapRange()
		for iter.Next() {
			out[fmt.Sprint(iter.Key().Interface())] = structToMap(iter.Value())
		}
		return out
	default:
		return v.Interface()
	}
}

// setConfigValue 按点号路径写入配置值。
//
// 支持形如 "bot.nickname"、"personality.profiles[0].name"、
// "log.library_log_levels.some_lib" 的路径。
func setConfigValue(root any, path string, value any) error {
	if root == nil {
		return fmt.Errorf("配置为空")
	}
	rv := reflect.ValueOf(root)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return fmt.Errorf("配置为空")
		}
		rv = rv.Elem()
	}
	segments, err := splitConfigPath(path)
	if err != nil {
		return err
	}
	cur := rv
	for i, seg := range segments {
		last := i == len(segments)-1
		// 父节点是 map 时，map 元素不可直接 Set，必须回写父 map。
		if mapValue, isMap, mapErr := asStringMap(cur); mapErr != nil {
			return mapErr
		} else if isMap {
			if seg.index >= 0 {
				return fmt.Errorf("字段 %s 所在 map 不支持数组下标", seg.name)
			}
			key := reflect.ValueOf(seg.name).Convert(mapValue.Type().Key())
			if last {
				target := reflect.New(mapValue.Type().Elem()).Elem()
				if err := assignReflectValue(target, value); err != nil {
					return err
				}
				mapValue.SetMapIndex(key, target)
				return nil
			}
			existing := mapValue.MapIndex(key)
			if !existing.IsValid() {
				// 不存在的键：创建零值并写回，便于新增 map 条目。
				zero := reflect.New(mapValue.Type().Elem()).Elem()
				mapValue.SetMapIndex(key, zero)
				existing = mapValue.MapIndex(key)
			}
			cur = existing
			continue
		}
		next, err := resolveSegment(cur, seg.name)
		if err != nil {
			return err
		}
		if seg.index >= 0 {
			if next.Kind() != reflect.Slice && next.Kind() != reflect.Array {
				return fmt.Errorf("字段 %s 不是数组", seg.name)
			}
			if seg.index >= next.Len() {
				return fmt.Errorf("数组索引 %d 越界（长度 %d）", seg.index, next.Len())
			}
			next = next.Index(seg.index)
		}
		if last {
			return assignReflectValue(next, value)
		}
		cur = next
		for cur.Kind() == reflect.Ptr {
			if cur.IsNil() {
				return fmt.Errorf("路径 %s 中间节点为空指针", path)
			}
			cur = cur.Elem()
		}
	}
	return nil
}

// asStringMap 判断 v 是否为字符串键的 map；是则返回该 map。
func asStringMap(v reflect.Value) (reflect.Value, bool, error) {
	for v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return reflect.Value{}, false, nil
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Map {
		return reflect.Value{}, false, nil
	}
	if v.Type().Key().Kind() != reflect.String {
		return reflect.Value{}, false, fmt.Errorf("字段所在 map 的键不是字符串")
	}
	return v, true, nil
}

// configSegment 是配置路径中的一段（可带数组下标）。
type configSegment struct {
	name  string
	index int
}

// splitConfigPath 解析点号路径与 [n] 下标。
func splitConfigPath(path string) ([]configSegment, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("路径不能为空")
	}
	raw := strings.Split(path, ".")
	out := make([]configSegment, 0, len(raw))
	for _, part := range raw {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("路径 %q 包含空段", path)
		}
		seg := configSegment{name: part, index: -1}
		if idx := strings.IndexByte(part, '['); idx >= 0 {
			if !strings.HasSuffix(part, "]") {
				return nil, fmt.Errorf("路径段 %q 的数组下标格式错误", part)
			}
			name := part[:idx]
			// 严格解析下标：拒绝 "1abc"、负数等非法写法，
			// 避免被误当成“无下标”而整体覆盖数组。
			n, err := strconv.Atoi(strings.TrimSpace(part[idx+1 : len(part)-1]))
			if err != nil {
				return nil, fmt.Errorf("路径段 %q 的数组下标不是数字", part)
			}
			if n < 0 {
				return nil, fmt.Errorf("路径段 %q 的数组下标不能为负数", part)
			}
			seg.name = name
			seg.index = n
		}
		out = append(out, seg)
	}
	return out, nil
}

// resolveSegment 在结构体 / map 中查找字段。
func resolveSegment(v reflect.Value, name string) (reflect.Value, error) {
	for v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return reflect.Value{}, fmt.Errorf("字段 %s 所在节点为空", name)
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue
			}
			if tomlName(field) == name || strings.EqualFold(field.Name, name) {
				return v.Field(i), nil
			}
		}
		return reflect.Value{}, fmt.Errorf("字段 %s 不存在", name)
	case reflect.Map:
		keyType := v.Type().Key()
		if keyType.Kind() != reflect.String {
			return reflect.Value{}, fmt.Errorf("字段 %s 所在 map 的键不是字符串", name)
		}
		key := reflect.ValueOf(name).Convert(keyType)
		existing := v.MapIndex(key)
		if existing.IsValid() {
			return existing, nil
		}
		// 不存在的键：创建一个零值并写回，便于新增 map 条目。
		elemType := v.Type().Elem()
		zero := reflect.New(elemType).Elem()
		v.SetMapIndex(key, zero)
		return v.MapIndex(key), nil
	default:
		return reflect.Value{}, fmt.Errorf("字段 %s 的父节点不是结构体或 map", name)
	}
}

// assignReflectValue 把 JSON 解码得到的值写入目标反射值。
func assignReflectValue(dst reflect.Value, value any) error {
	if !dst.CanSet() {
		return fmt.Errorf("字段不可写")
	}
	// 通过 JSON 往返完成类型转换（兼容 float64 / []any / map[string]any 等）。
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("值无法序列化: %w", err)
	}
	target := reflect.New(dst.Type())
	if err := json.Unmarshal(data, target.Interface()); err != nil {
		return fmt.Errorf("值类型不匹配: %w", err)
	}
	dst.Set(target.Elem())
	return nil
}

// ---------------------------------------------------------------------------
// 模型配置
// ---------------------------------------------------------------------------

// registerModelRoutes 注册模型配置与提供商连通性测试路由。
func registerModelRoutes(g *gin.RouterGroup, a *api) {
	g.GET("/model", a.handleModelGet)
	g.PUT("/model", a.handleModelPut)
	g.POST("/model/reload", a.handleModelReload)
	g.POST("/model/providers/:name/test", a.handleProviderTest)
	g.GET("/model/providers/:name/models", a.handleProviderTest)
}

// handleModelGet 返回 model_config.toml（API Key 已由 json:"-" 隐藏）。
func (a *api) handleModelGet(c *gin.Context) {
	if a.deps.Config == nil {
		notImplemented503(c, "配置管理器")
		return
	}
	cfg := a.deps.Config.ModelConfig()
	if cfg == nil {
		if _, err := a.deps.Config.Reload(); err != nil {
			jsonError(c, http.StatusInternalServerError, "config_unavailable", "加载模型配置失败: "+err.Error())
			return
		}
		cfg = a.deps.Config.ModelConfig()
	}
	c.JSON(http.StatusOK, gin.H{
		"config":  cfg,
		"version": config.ModelConfigVersion,
		"path":    a.deps.Config.ModelPath(),
	})
}

// handleModelPut 保存模型配置并热重载 LLM 管理器。
func (a *api) handleModelPut(c *gin.Context) {
	if a.deps.Config == nil {
		notImplemented503(c, "配置管理器")
		return
	}
	var cfg config.ModelConfig
	if err := c.ShouldBindJSON(&cfg); err != nil {
		jsonError(c, http.StatusBadRequest, "bad_request", "模型配置 JSON 解析失败: "+err.Error())
		return
	}
	// 前端可能不回传 api_key（json:"-"），沿用已有值避免被清空。
	if existing := a.deps.Config.ModelConfig(); existing != nil {
		for i := range cfg.APIProviders {
			if strings.TrimSpace(cfg.APIProviders[i].APIKey) != "" {
				continue
			}
			if old, ok := existing.Provider(cfg.APIProviders[i].Name); ok {
				cfg.APIProviders[i].APIKey = old.APIKey
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		jsonError(c, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	if err := a.deps.Config.SaveModelConfig(&cfg); err != nil {
		jsonError(c, http.StatusInternalServerError, "save_failed", "保存模型配置失败: "+err.Error())
		return
	}
	if a.deps.LLM != nil {
		a.deps.LLM.Reload(&cfg)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "config": cfg, "version": config.ModelConfigVersion})
}

// handleModelReload 重新读取磁盘上的模型配置并热重载。
func (a *api) handleModelReload(c *gin.Context) {
	if a.deps.Config == nil {
		notImplemented503(c, "配置管理器")
		return
	}
	if _, err := a.deps.Config.Reload(); err != nil {
		jsonError(c, http.StatusInternalServerError, "reload_failed", "重载配置失败: "+err.Error())
		return
	}
	cfg := a.deps.Config.ModelConfig()
	if a.deps.LLM != nil && cfg != nil {
		a.deps.LLM.Reload(cfg)
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "config": cfg})
}

// handleProviderTest 调用提供商的 /models 接口验证连通性。
func (a *api) handleProviderTest(c *gin.Context) {
	if a.deps.Config == nil {
		notImplemented503(c, "配置管理器")
		return
	}
	name := strings.TrimSpace(c.Param("name"))
	cfg := a.deps.Config.ModelConfig()
	if cfg == nil {
		jsonError(c, http.StatusServiceUnavailable, "config_unavailable", "模型配置未加载")
		return
	}
	provider, ok := cfg.Provider(name)
	if !ok {
		jsonError(c, http.StatusNotFound, "not_found", "API 提供商不存在: "+name)
		return
	}
	client := newLLMClient(*provider)
	models, err := client.ListModels()
	if err != nil {
		jsonError(c, http.StatusBadGateway, "provider_unreachable", "连接提供商失败: "+err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":  true,
		"provider": provider.Name,
		"models":   models,
		"count":    len(models),
	})
}

// newLLMClient 依据 client_type 创建模型客户端。
func newLLMClient(provider config.APIProvider) llm.Client {
	switch provider.ClientType {
	case "gemini":
		return llm.NewGeminiClient(provider)
	case "openai_responses":
		return llm.NewResponsesClient(provider)
	default:
		return llm.NewOpenAIClient(provider)
	}
}
