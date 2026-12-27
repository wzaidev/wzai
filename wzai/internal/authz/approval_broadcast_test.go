package authz

// 待审批请求的**决议广播**回归测试。
//
// 背景：同会话同命令的审批请求会被去重成**一条**（Submit 返回同一个 ID），
// 于是可能有多个调用方同时等待这一条请求。
//
// 早期实现把决议往一个**带缓冲的 channel** 里写一个值：
//
//	entry.ch <- d
//	close(entry.ch)
//
// 缓冲 channel 的写只唤醒**一个**等待方；另一个等待方从已关闭的 channel
// 读到**零值** Decision（Approved=false、Source=""、Reason=""），
// 把「操作员已批准」误判成「被拒绝」——而且这个误判是**静默**的
// （Source 为空，连原因都没有）。
//
// 修复：改为**广播**——把决议存进 entry，然后关闭 channel，
// 所有等待方都被唤醒并读到同一份决议。

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// newBroadcastTestGate 建一个审批门（AskWait=0：只提交不等待）。
func newBroadcastTestGate(t *testing.T) *Gate {
	t.Helper()
	return NewGateAtPath(ApprovalOptions{
		Mode:            ModeAsk,
		AutoApproveSafe: true,
		AskWait:         0,
	}, nil, filepath.Join(t.TempDir(), "approval_state.json"))
}

// TestAllWaitersSeeTheSameDecision 验证多个等待方看到同一份决议。
//
// 这是去重 + 单播 channel 的组合缺陷：两个调用方提交同一条命令
// （拿到同一个请求 ID），都去等；操作员批准后，
// **两个调用方都应该看到「已批准」**。
func TestAllWaitersSeeTheSameDecision(t *testing.T) {
	g := newBroadcastTestGate(t)

	// 两个调用方提交同一条命令 → 去重成同一个请求。
	id1 := g.Submit(PendingRequest{Session: "s", Tool: "run_command", Command: "cp a b", Risk: "needs_approval"})
	id2 := g.Submit(PendingRequest{Session: "s", Tool: "run_command", Command: "cp a b", Risk: "needs_approval"})
	if id1 != id2 {
		t.Fatalf("同会话同命令应去重成同一个请求，实际 %s != %s", id1, id2)
	}

	const waiters = 3
	results := make([]Decision, waiters)
	var wg sync.WaitGroup
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			d, err := g.Wait(context.Background(), id1, 5*time.Second)
			if err != nil {
				t.Errorf("Wait 出错: %v", err)
				return
			}
			results[idx] = d
		}(i)
	}

	// 给等待方一点时间进入 Wait。
	time.Sleep(100 * time.Millisecond)
	if !g.Resolve(id1, true, false) {
		t.Fatal("Resolve 应成功")
	}

	wg.Wait()

	for i, d := range results {
		if !d.Approved {
			t.Errorf("等待方 %d 应看到「已批准」，实际 approved=%v source=%q reason=%q",
				i, d.Approved, d.Source, d.Reason)
		}
		if d.Source != "human" {
			t.Errorf("等待方 %d 的 source 应为 human，实际 %q", i, d.Source)
		}
		if d.RequestID != id1 {
			t.Errorf("等待方 %d 的 RequestID 应为 %s，实际 %q", i, id1, d.RequestID)
		}
	}
}

// TestWaitersSeeRejectionToo 验证拒绝决议同样广播给所有等待方。
func TestWaitersSeeRejectionToo(t *testing.T) {
	g := newBroadcastTestGate(t)

	id := g.Submit(PendingRequest{Session: "s2", Tool: "run_command", Command: "rm -rf x", Risk: "dangerous"})

	const waiters = 2
	results := make([]Decision, waiters)
	var wg sync.WaitGroup
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			d, _ := g.Wait(context.Background(), id, 5*time.Second)
			results[idx] = d
		}(i)
	}

	time.Sleep(100 * time.Millisecond)
	if !g.Resolve(id, false, false) {
		t.Fatal("Resolve 应成功")
	}
	wg.Wait()

	for i, d := range results {
		if d.Approved {
			t.Errorf("等待方 %d 应看到「被拒绝」，实际已批准", i)
		}
		if d.Source != "human" {
			t.Errorf("等待方 %d 的 source 应为 human，实际 %q（空 source 说明拿到了零值 Decision）", i, d.Source)
		}
	}
}

// TestWaitAfterResolveReturnsDecision 验证决议产生后再 Wait 也能拿到结果。
func TestWaitAfterResolveReturnsDecision(t *testing.T) {
	g := newBroadcastTestGate(t)

	id := g.Submit(PendingRequest{Session: "s3", Tool: "run_command", Command: "cp a b", Risk: "needs_approval"})
	if !g.Resolve(id, true, false) {
		t.Fatal("Resolve 应成功")
	}
	// 请求已被移出 pending，但决议仍在 resolved 表里。
	d, err := g.Wait(context.Background(), id, time.Second)
	if err != nil {
		t.Fatalf("Wait 应返回决议而不是错误: %v", err)
	}
	if !d.Approved {
		t.Fatalf("应返回「已批准」的决议，实际 %+v", d)
	}
}
