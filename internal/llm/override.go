package llm

import (
	"context"
	"fmt"
	"strings"

	"github.com/maibot/maibot/internal/config"
)

// ModelOverride is a per-request model/provider override (for example a
// group-scoped model configured in the control plane). It only affects the
// single request whose context carries it; other sessions/groups keep using
// the configured provider list.
type ModelOverride struct {
	Provider   string
	BaseURL    string
	Model      string
	APIKey     string
	APIKeys    []string
	ClientType string
}

// IsZero reports whether no override field is set.
func (o ModelOverride) IsZero() bool {
	return strings.TrimSpace(o.Provider) == "" &&
		strings.TrimSpace(o.BaseURL) == "" &&
		strings.TrimSpace(o.Model) == "" &&
		strings.TrimSpace(o.APIKey) == "" &&
		len(o.APIKeys) == 0 &&
		strings.TrimSpace(o.ClientType) == ""
}

type modelOverrideKey struct{}

// WithModelOverride attaches a per-request override to ctx.
func WithModelOverride(ctx context.Context, ov ModelOverride) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ov.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, modelOverrideKey{}, ov)
}

// ModelOverrideFrom extracts a per-request override from ctx.
func ModelOverrideFrom(ctx context.Context) (*ModelOverride, bool) {
	if ctx == nil {
		return nil, false
	}
	ov, ok := ctx.Value(modelOverrideKey{}).(ModelOverride)
	if !ok || ov.IsZero() {
		return nil, false
	}
	return &ov, true
}

// completeOverride performs a chat call using the override provider/model/key
// directly (without touching other requests' routing or health state).
func (m *Manager) completeOverride(ctx context.Context, taskName string, ov *ModelOverride, req *ChatRequest) (*ChatResponse, config.ModelInfo, error) {
	cfg := m.Config()
	if cfg == nil {
		return nil, config.ModelInfo{}, errNoModels
	}
	task, _ := cfg.Task(taskName)

	providerName := strings.TrimSpace(ov.Provider)
	if providerName == "" {
		providerName = "group_override"
	}
	var provider config.APIProvider
	if base, ok := cfg.Provider(providerName); ok && base != nil {
		provider = *base
	} else {
		// Inherit transport defaults from the configured provider of the
		// task's first candidate (so auth style / client type stay consistent),
		// while using the override name/URL/key/model.
		if cands := m.Orders(taskName); len(cands) > 0 {
			if base, ok := cfg.Provider(cands[0].APIProvider); ok && base != nil {
				provider = *base
			}
		}
	}
	inheritedClientType := provider.ClientType
	provider.Name = providerName
	if strings.TrimSpace(ov.BaseURL) != "" {
		provider.BaseURL = strings.TrimSpace(ov.BaseURL)
	}
	if strings.TrimSpace(ov.ClientType) != "" {
		provider.ClientType = strings.TrimSpace(ov.ClientType)
		if provider.ClientType == "anthropic" && inheritedClientType != "anthropic" {
			// 从 OpenAI/Gemini 切换到 Anthropic 覆盖时重置为 Anthropic 默认鉴权。
			provider.AuthType = config.AuthHeader
			provider.AuthHeaderName = ""
			provider.AuthHeaderPrefix = ""
			provider.AuthQueryName = ""
		}
	}
	if len(ov.APIKeys) > 0 {
		keys := make([]string, 0, len(ov.APIKeys)+1)
		if strings.TrimSpace(ov.APIKey) != "" {
			keys = append(keys, strings.TrimSpace(ov.APIKey))
		}
		keys = append(keys, ov.APIKeys...)
		provider.APIKey = ""
		provider.APIKeys = keys
	} else if strings.TrimSpace(ov.APIKey) != "" {
		provider.APIKey = strings.TrimSpace(ov.APIKey)
		// 单 key 覆盖不能与旧提供方密钥池混用。
		provider.APIKeys = nil
	}
	if provider.ClientType == "" {
		provider.ClientType = "openai"
	}
	if provider.AuthType == "" {
		if provider.ClientType == "anthropic" {
			provider.AuthType = config.AuthHeader
			if provider.AuthHeaderName == "" {
				provider.AuthHeaderName = "x-api-key"
			}
		} else {
			provider.AuthType = config.AuthBearer
		}
	}
	if provider.AuthHeaderName == "" {
		if provider.ClientType == "anthropic" && provider.AuthType == config.AuthHeader {
			provider.AuthHeaderName = "x-api-key"
		} else {
			provider.AuthHeaderName = "Authorization"
		}
	}
	if provider.AuthHeaderPrefix == "" && provider.ClientType != "anthropic" {
		provider.AuthHeaderPrefix = "Bearer"
	}
	if provider.AuthQueryName == "" {
		provider.AuthQueryName = "api_key"
	}
	if provider.MaxRetry < 1 {
		provider.MaxRetry = 1
	}
	if provider.Timeout <= 0 {
		provider.Timeout = 120
	}

	modelName := strings.TrimSpace(ov.Model)
	if modelName == "" {
		if cands := m.Orders(taskName); len(cands) > 0 {
			modelName = cands[0].ModelIdentifier
			if modelName == "" {
				modelName = cands[0].Name
			}
		}
	}
	if modelName == "" {
		return nil, config.ModelInfo{}, fmt.Errorf("群级模型覆盖缺少 model")
	}
	if strings.TrimSpace(provider.BaseURL) == "" && provider.ClientType != "gemini" && provider.ClientType != "anthropic" {
		return nil, config.ModelInfo{}, fmt.Errorf("群级模型覆盖缺少 base_url")
	}

	client := newClient(provider)
	prepared := *req
	prepared.Model = modelName
	prepared.ReqCtx = ctx
	if provider.ForceStreamMode {
		prepared.ForceStream = true
	}
	if prepared.MaxTokens == nil && task.MaxTokens > 0 {
		v := task.MaxTokens
		prepared.MaxTokens = &v
	}
	resp, err := client.Chat(&prepared)
	if err != nil {
		return nil, config.ModelInfo{}, err
	}
	if resp.Model == "" {
		resp.Model = modelName
	}
	resp.Provider = provider.Name
	return resp, config.ModelInfo{
		Name: modelName, ModelIdentifier: modelName, APIProvider: provider.Name, ModelType: "llm",
	}, nil
}
