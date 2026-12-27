package messagereceive

import (
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/db"
)

// datamodelSessionRecord 是测试用的 ChatSession 别名，避免测试文件直接构造 db.ChatSession。
type datamodelSessionRecord = db.ChatSession

// sessionFromDBRecord 把 db.ChatSession 转换为 BotChatSession。
func sessionFromDBRecord(record *db.ChatSession) *BotChatSession {
	return sessionFromDB(record)
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func strPtr(s string) *string { return &s }

// mockCompressor 是测试用 ImageCompressor。
type mockCompressor struct {
	compressed []byte
	err        error
}

func (m *mockCompressor) Compress(imageBytes []byte, maxBytes int) ([]byte, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.compressed, nil
}

// buildTestSessionMessage 构造测试用 SessionMessage。
func buildTestSessionMessage(text string) *datamodel.SessionMessage {
	seq := datamodel.NewMessageSequence()
	if text != "" {
		seq.Add(&datamodel.TextComponent{Text: text})
	}
	return &datamodel.SessionMessage{
		MessageID:   "m1",
		Platform:    "qq",
		RawMessage:  seq,
		MessageInfo: datamodel.MessageInfo{UserInfo: datamodel.UserInfo{UserID: "u1", UserNickname: "nick"}},
	}
}
