package app

// 学习链路的回归测试（learning_loop.go）。
//
// 关键回归点：提示词模板里写的是单花括号 {chat_str}，
// 而 prompt.Manager.Render 遇到**缺失的内容块**会直接报错。
// 旧实现是「先渲染、再 ReplaceAll」—— 渲染在缺 {chat_str} 时就已经失败了，
// ReplaceAll 永远执行不到 → learnExpressions / learnJargon 每次都失败，
// 整条学习链路是坏的，而且**没有任何报错冒到调用方**。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maibot/maibot/internal/prompt"
)

// TestRenderPromptInjectsChatStr 验证对话文本被正确注入模板。
func TestRenderPromptInjectsChatStr(t *testing.T) {
	pm := prompt.NewManager()
	require.NoError(t, pm.LoadPrompts())

	p, err := pm.GetPrompt("learn_style")
	require.NoError(t, err, "应能取到 learn_style 提示词")

	l := newLearningLoop(nil, nil, pm, nil)
	out, err := l.renderPrompt(p, "用户说：今天天气不错")
	require.NoError(t, err, "渲染不应因缺少 {chat_str} 而失败")
	assert.Contains(t, out, "今天天气不错", "对话文本应被注入模板")
	assert.NotContains(t, out, "{chat_str}", "占位符不应残留在结果里")
}

// TestRenderPromptNilPrompt 验证空提示词返回错误而不是 panic。
func TestRenderPromptNilPrompt(t *testing.T) {
	pm := prompt.NewManager()
	l := newLearningLoop(nil, nil, pm, nil)
	_, err := l.renderPrompt(nil, "x")
	assert.Error(t, err)
}

// TestRenderPromptDoesNotMutateCaller 验证渲染不会污染调用方持有的提示词实例。
func TestRenderPromptDoesNotMutateCaller(t *testing.T) {
	pm := prompt.NewManager()
	require.NoError(t, pm.LoadPrompts())

	p, err := pm.GetPrompt("learn_style")
	require.NoError(t, err)

	l := newLearningLoop(nil, nil, pm, nil)
	_, err = l.renderPrompt(p, "第一次的对话")
	require.NoError(t, err)

	// 同一个实例再渲染一次，应当用上一次的上下文（后注册覆盖先注册），
	// 而不是把第一次的内容带进来。
	out, err := l.renderPrompt(p, "第二次的对话")
	require.NoError(t, err)
	assert.Contains(t, out, "第二次的对话")
	assert.NotContains(t, out, "第一次的对话")
}
