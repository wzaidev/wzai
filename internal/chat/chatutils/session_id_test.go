package chatutils

import (
	"testing"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

// TestCalculateSessionIDConsistency 验证会话 ID 计算的复用语义。
//
// 对应 Python SessionUtils.calculate_session_id：相同入参必须产生相同 ID，
// 这是 ChatManager 会话复用与持久化去重的基础。
func TestCalculateSessionIDConsistency(t *testing.T) {
	id1, err := datamodel.CalculateSessionID("qq", "u1", "", "a1", "s1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	id2, err := datamodel.CalculateSessionID("qq", "u1", "", "a1", "s1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("相同入参应产生相同 session_id: %s != %s", id1, id2)
	}

	groupID, _ := datamodel.CalculateSessionID("qq", "u1", "g1", "a1", "s1")
	if groupID == id1 {
		t.Fatalf("群聊与私聊不应产生相同 session_id")
	}

	id3, _ := datamodel.CalculateSessionID("qq", "u1", "", "a2", "s1")
	if id3 == id1 {
		t.Fatalf("不同账号应产生不同 session_id")
	}

	id4, _ := datamodel.CalculateSessionID("qq", "u1", "", "a1", "s2")
	if id4 == id1 {
		t.Fatalf("不同 scope 应产生不同 session_id")
	}

	// 用户与群组都为空时应返回错误。
	if _, err := datamodel.CalculateSessionID("qq", "", "", "", ""); err == nil {
		t.Fatal("用户与群组都为空应返回错误")
	}
}
