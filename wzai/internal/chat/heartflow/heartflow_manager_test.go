package heartflow

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// mockRuntime 是测试用 Runtime 实现。
type mockRuntime struct {
	mu        sync.Mutex
	started   bool
	stopped   bool
	messages  []any
	frequency float64
	cleared   bool
	startErr  error
	stopErr   error
}

func (r *mockRuntime) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.startErr != nil {
		return r.startErr
	}
	r.started = true
	return nil
}

func (r *mockRuntime) Stop(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopErr != nil {
		return r.stopErr
	}
	r.stopped = true
	return nil
}

func (r *mockRuntime) RegisterMessage(ctx context.Context, message any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, message)
	return nil
}

func (r *mockRuntime) AdjustTalkFrequency(frequency float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frequency = frequency
}

func (r *mockRuntime) ClearContext(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleared = true
	return nil
}

// mockPolicy 是测试用 SessionPolicy。
type mockPolicy struct {
	allowed bool
	err     error
}

func (p *mockPolicy) IsAllowed(ctx context.Context, sessionID string) (bool, error) {
	if p.err != nil {
		return false, p.err
	}
	return p.allowed, nil
}

func TestGetOrCreateHeartflowChat_Create(t *testing.T) {
	rt := &mockRuntime{}
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return rt, nil
	}, &mockPolicy{allowed: true})

	chat, err := manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if chat != rt {
		t.Fatal("应返回创建的运行时")
	}
	if !rt.started {
		t.Fatal("运行时应已启动")
	}
	if manager.ActiveChatCount() != 1 {
		t.Fatalf("活跃数应为 1, 实际 %d", manager.ActiveChatCount())
	}
}

func TestGetOrCreateHeartflowChat_Reuse(t *testing.T) {
	rt := &mockRuntime{}
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return rt, nil
	}, &mockPolicy{allowed: true})

	chat1, _ := manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	chat2, _ := manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	if chat1 != chat2 {
		t.Fatal("相同 session_id 应复用运行时")
	}
	if manager.ActiveChatCount() != 1 {
		t.Fatalf("复用后活跃数应为 1, 实际 %d", manager.ActiveChatCount())
	}
}

func TestGetOrCreateHeartflowChat_PolicyDenied(t *testing.T) {
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return &mockRuntime{}, nil
	}, &mockPolicy{allowed: false})

	_, err := manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	if err == nil {
		t.Fatal("策略拒绝时应返回错误")
	}
	if _, ok := err.(*PolicyDeniedError); !ok {
		t.Fatalf("应返回 PolicyDeniedError, 实际 %T", err)
	}
}

func TestGetOrCreateHeartflowChat_FactoryError(t *testing.T) {
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return nil, fmt.Errorf("创建失败")
	}, &mockPolicy{allowed: true})

	_, err := manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	if err == nil {
		t.Fatal("工厂失败时应返回错误")
	}
}

func TestClearChatHistoryContext(t *testing.T) {
	rt := &mockRuntime{}
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return rt, nil
	}, &mockPolicy{allowed: true})

	manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	had, err := manager.ClearChatHistoryContext(context.Background(), "s1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !had {
		t.Fatal("存在运行时时应返回 true")
	}
	if !rt.stopped {
		t.Fatal("运行时应已停止")
	}
	if manager.HasChat("s1") {
		t.Fatal("清理后不应再存在")
	}
}

func TestClearChatHistoryContext_NotExists(t *testing.T) {
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return &mockRuntime{}, nil
	}, &mockPolicy{allowed: true})

	had, _ := manager.ClearChatHistoryContext(context.Background(), "nonexistent")
	if had {
		t.Fatal("不存在的会话应返回 false")
	}
}

func TestShutdown(t *testing.T) {
	rt1 := &mockRuntime{}
	rt2 := &mockRuntime{}
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		if sessionID == "s1" {
			return rt1, nil
		}
		return rt2, nil
	}, &mockPolicy{allowed: true})

	manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	manager.GetOrCreateHeartflowChat(context.Background(), "s2")

	if err := manager.Shutdown(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !rt1.stopped || !rt2.stopped {
		t.Fatal("所有运行时应已停止")
	}
	if manager.ActiveChatCount() != 0 {
		t.Fatalf("关停后活跃数应为 0, 实际 %d", manager.ActiveChatCount())
	}
}

func TestShutdown_WithFailure(t *testing.T) {
	rt := &mockRuntime{stopErr: fmt.Errorf("stop failed")}
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return rt, nil
	}, &mockPolicy{allowed: true})

	manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	err := manager.Shutdown(context.Background())
	if err == nil {
		t.Fatal("有失败时应返回错误")
	}
}

func TestAdjustTalkFrequency(t *testing.T) {
	rt := &mockRuntime{}
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return rt, nil
	}, &mockPolicy{allowed: true})

	manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	manager.AdjustTalkFrequency("s1", 0.5)
	if rt.frequency != 0.5 {
		t.Fatalf("频率应为 0.5, 实际 %v", rt.frequency)
	}
}

func TestAdjustTalkFrequency_NotFound(t *testing.T) {
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return &mockRuntime{}, nil
	}, &mockPolicy{allowed: true})
	// 不应 panic。
	manager.AdjustTalkFrequency("nonexistent", 0.5)
}

func TestEviction_OverLimit(t *testing.T) {
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return &mockRuntime{}, nil
	}, &mockPolicy{allowed: true})

	// 创建超过上限数量的运行时。
	for i := 0; i < MaxActiveChats+5; i++ {
		manager.GetOrCreateHeartflowChat(context.Background(), fmt.Sprintf("s%d", i))
	}
	// 超过上限的旧会话（无活跃）应被淘汰，但只有超过 24 小时无消息的才会被淘汰。
	// 由于刚创建，lastActive 都是当前时间，不会被淘汰。
	if manager.ActiveChatCount() < MaxActiveChats {
		t.Fatalf("刚创建的会话不应被淘汰, 活跃数 %d", manager.ActiveChatCount())
	}
}

func TestEviction_ExpiredChatsEvicted(t *testing.T) {
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return &mockRuntime{}, nil
	}, &mockPolicy{allowed: true})

	// 创建一个旧会话。
	manager.GetOrCreateHeartflowChat(context.Background(), "old")
	// 手动设置旧会话的活跃时间为 25 小时前。
	manager.mu.Lock()
	manager.lastActive["old"] = float64(time.Now().Add(-25*time.Hour).UnixNano()) / 1e9
	manager.mu.Unlock()

	// 创建新的会话直到超过上限。
	for i := 0; i < MaxActiveChats; i++ {
		manager.GetOrCreateHeartflowChat(context.Background(), fmt.Sprintf("new%d", i))
	}

	// old 应被淘汰。
	if manager.HasChat("old") {
		t.Fatal("超过 24 小时无消息的旧会话应被淘汰")
	}
}

func TestEnsureRunningDuringShutdown(t *testing.T) {
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return &mockRuntime{}, nil
	}, &mockPolicy{allowed: true})
	manager.Shutdown(context.Background())
	_, err := manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	if err == nil {
		t.Fatal("关停后创建应返回错误")
	}
}

func TestClosePolicyBlockedChats(t *testing.T) {
	rt := &mockRuntime{}
	manager := NewHeartflowManager(func(sessionID string) (Runtime, error) {
		return rt, nil
	}, &mockPolicy{allowed: true})

	manager.GetOrCreateHeartflowChat(context.Background(), "s1")
	// 策略变更为拒绝。
	manager.mu.Lock()
	manager.policy = &mockPolicy{allowed: false}
	manager.mu.Unlock()
	manager.ClosePolicyBlockedChats(context.Background())
	if manager.HasChat("s1") {
		t.Fatal("被禁用的运行实例应被停止并注销")
	}
	if !rt.stopped {
		t.Fatal("运行时应已停止")
	}
}
