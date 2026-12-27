package messagereceive

import (
	"testing"

	"github.com/stretchr/testify/assert"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
)

func TestSessionFromDB_RoundTrip(t *testing.T) {
	accountID := "acc1"
	scope := "scope1"
	userID := "u1"
	userNickname := "昵称"
	userCardname := "备注"
	groupID := "g1"
	groupName := "群名"
	lastActive := parseTime("2024-01-01T00:00:00Z")
	created := parseTime("2023-01-01T00:00:00Z")

	record := &datamodelSessionRecord{
		SessionID:           "s1",
		Platform:            "qq",
		AccountID:           &accountID,
		Scope:               &scope,
		UserID:              &userID,
		UserNickname:        &userNickname,
		UserCardname:        &userCardname,
		GroupID:             &groupID,
		GroupName:           &groupName,
		CreatedTimestamp:    created,
		LastActiveTimestamp: &lastActive,
	}

	session := sessionFromDBRecord(record)
	assert.Equal(t, "s1", session.SessionID)
	assert.Equal(t, "qq", session.Platform)
	assert.Equal(t, "acc1", session.AccountID)
	assert.Equal(t, "scope1", session.Scope)
	assert.Equal(t, "u1", session.UserID)
	assert.Equal(t, "昵称", session.UserNickname)
	assert.Equal(t, "备注", session.UserCardname)
	assert.Equal(t, "g1", session.GroupID)
	assert.Equal(t, "群名", session.GroupName)
	assert.Equal(t, created, session.CreatedTimestamp)
	assert.Equal(t, lastActive, session.LastActiveTimestamp)
	assert.True(t, session.IsGroupSession())
}

func TestBotChatSession_IsGroupSession(t *testing.T) {
	session := &BotChatSession{GroupID: "g1"}
	assert.True(t, session.IsGroupSession())

	session = &BotChatSession{UserID: "u1"}
	assert.False(t, session.IsGroupSession())
}

func TestBotChatSession_TargetID(t *testing.T) {
	groupSession := &BotChatSession{GroupID: "g1", UserID: "u1"}
	assert.Equal(t, "g1", groupSession.TargetID())

	privateSession := &BotChatSession{UserID: "u1"}
	assert.Equal(t, "u1", privateSession.TargetID())
}

func TestBotChatSession_CheckTypes(t *testing.T) {
	session := &BotChatSession{AcceptFormat: []string{"text", "image"}}
	assert.True(t, session.CheckTypes([]string{"text"}))
	assert.True(t, session.CheckTypes([]string{"text", "image"}))
	assert.False(t, session.CheckTypes([]string{"voice"}))
}

func TestBotChatSession_UpdateActiveTime(t *testing.T) {
	session := &BotChatSession{}
	old := session.LastActiveTimestamp
	session.UpdateActiveTime()
	assert.True(t, session.LastActiveTimestamp.After(old) || session.LastActiveTimestamp.Equal(old))
}

func TestBotChatSession_SetContext(t *testing.T) {
	session := &BotChatSession{}
	msg := &datamodel.SessionMessage{MessageID: "m1"}
	session.SetContext(msg)
	assert.NotNil(t, session.Context)
	assert.Equal(t, "m1", session.Context.Message.MessageID)
}

func TestSessionContext_UpdateTemplate(t *testing.T) {
	ctx := &SessionContext{}
	ctx.UpdateTemplate("tmpl1")
	assert.NotNil(t, ctx.TemplateName)
	assert.Equal(t, "tmpl1", *ctx.TemplateName)
}

func TestNormalizeIdentityText(t *testing.T) {
	assert.Equal(t, "hello", normalizeIdentityText("  hello  "))
	assert.Equal(t, "", normalizeIdentityText("   "))
}

func TestOptionalString(t *testing.T) {
	assert.Nil(t, optionalString(""))
	assert.Nil(t, optionalString("  "))
	val := optionalString("hello")
	assert.NotNil(t, val)
	assert.Equal(t, "hello", *val)
}

func TestDefaultRouteResolver(t *testing.T) {
	resolver := DefaultRouteResolver{}
	msg := &datamodel.SessionMessage{
		Platform:  "qq",
		AccountID: strPtr("acc1"),
		Scope:     strPtr("scope1"),
	}
	key := resolver.ResolveMessage(msg)
	assert.Equal(t, "qq", key.Platform)
	assert.Equal(t, "acc1", key.AccountID)
	assert.Equal(t, "scope1", key.Scope)
}

func TestDefaultRouteResolver_AdditionalConfig(t *testing.T) {
	resolver := DefaultRouteResolver{}
	msg := &datamodel.SessionMessage{
		Platform: "qq",
		MessageInfo: datamodel.MessageInfo{
			AdditionalConfig: map[string]any{
				"account_id": "acc2",
				"scope":      "scope2",
			},
		},
	}
	key := resolver.ResolveMessage(msg)
	assert.Equal(t, "acc2", key.AccountID)
	assert.Equal(t, "scope2", key.Scope)
}

func TestDefaultRouteResolver_Nil(t *testing.T) {
	resolver := DefaultRouteResolver{}
	key := resolver.ResolveMessage(nil)
	assert.Equal(t, RouteKey{}, key)
}

func TestMsgIDMapping(t *testing.T) {
	m := NewMsgIDMapping()
	m.Set("m1", "内容", datamodel.UserInfo{UserID: "u1", UserNickname: "nick"})

	entry, ok := m.Get("m1")
	assert.True(t, ok)
	assert.Equal(t, "内容", entry.Content)
	assert.Equal(t, "u1", entry.Sender.UserID)

	_, ok = m.Get("nonexistent")
	assert.False(t, ok)
}

func TestProcessReceivedImages_NoOversized(t *testing.T) {
	components := []datamodel.Component{
		&datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: []byte("small")}},
	}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress, nil)
	assert.Equal(t, 0, report.CompressedCount)
	assert.Equal(t, 0, report.DiscardedCount)
}

func TestProcessReceivedImages_Discard(t *testing.T) {
	components := []datamodel.Component{
		&datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: make([]byte, 200)}},
	}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedDiscard, nil)
	assert.Equal(t, 1, report.DiscardedCount)
	assert.Equal(t, 200, report.DiscardedBytes)
}

func TestProcessReceivedImages_Compress(t *testing.T) {
	components := []datamodel.Component{
		&datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: make([]byte, 200)}},
	}
	compressor := &mockCompressor{compressed: []byte("compressed")}
	report := ProcessReceivedImagesInMessage(components, 100, OversizedCompress, compressor)
	assert.Equal(t, 1, report.CompressedCount)
	assert.True(t, report.OriginalBytes > 0)
}

func TestProcessReceivedImages_ZeroMaxSize(t *testing.T) {
	components := []datamodel.Component{
		&datamodel.ImageComponent{ByteComponent: datamodel.ByteComponent{BinaryData: make([]byte, 200)}},
	}
	report := ProcessReceivedImagesInMessage(components, 0, OversizedCompress, nil)
	assert.Equal(t, 0, report.CompressedCount)
}

func TestSha256Hex(t *testing.T) {
	hex := sha256Hex([]byte("test"))
	if len(hex) != 64 {
		t.Fatalf("SHA256 hex 应为 64 字符, 实际 %d", len(hex))
	}
}
