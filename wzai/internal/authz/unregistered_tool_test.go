package authz

// 未登记工具的「默认开放」行为回归测试（authz.go）。
//
// 这是一个**已知的、刻意保留的风险**：未在 defaultToolLevels 里登记的工具
// 默认按开放处理（LevelOpen）—— 改成默认拒绝会影响现有工具的可用性。
//
// 本次改动没有改变这个判定，只是让「漏登记」这件事**在日志里可见**：
// 每个未登记的工具名只告警一次（去重，避免刷屏）。
//
// 所以这里钉住两件事：
//  1. 判定结果**不变** —— 未登记 → LevelOpen，登记后 → 登记的级别；
//  2. 登记之后不再走「未登记」分支（告警去重集合随之更新）。

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnregisteredToolStaysOpenButIsRemembered 验证未登记工具仍按开放处理。
func TestUnregisteredToolStaysOpenButIsRemembered(t *testing.T) {
	p := NewPolicy()

	// 未登记 → 开放（既有行为，不得改变）。
	assert.Equal(t, LevelOpen, p.ToolLevelOf("some_unregistered_tool"))

	// 重复查询结果一致（告警去重不影响判定）。
	assert.Equal(t, LevelOpen, p.ToolLevelOf("some_unregistered_tool"))
	assert.Equal(t, LevelOpen, p.ToolLevelOf(" some_unregistered_tool "))

	// 登记之后按登记的级别走。
	p.SetToolLevel("some_unregistered_tool", LevelAdmin)
	assert.Equal(t, LevelAdmin, p.ToolLevelOf("some_unregistered_tool"))
}

// TestToolLevelWarnOnceIsRaceFree 验证并发查询未登记工具是安全的。
//
// 告警去重集合是共享状态，在 RLock 之外写过一次 —— 并发查询时
// 必须由锁保护，否则就是数据竞争。
func TestToolLevelWarnOnceIsRaceFree(t *testing.T) {
	p := NewPolicy()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				assert.Equal(t, LevelOpen, p.ToolLevelOf("concurrent_unregistered"))
			}
		}()
	}
	wg.Wait()

	p.mu.RLock()
	warned := len(p.warnedTools)
	p.mu.RUnlock()
	require.Equal(t, 1, warned, "同一个工具名只应告警一次")
}
