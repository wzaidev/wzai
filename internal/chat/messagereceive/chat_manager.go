package messagereceive

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	datamodel "github.com/maibot/maibot/internal/common/datamodel"
	"github.com/maibot/maibot/internal/common/logger"
	"github.com/maibot/maibot/internal/db"
)

// SessionContext 是会话上下文。
//
// 对应 Python：chat_manager.SessionContext。
type SessionContext struct {
	Message      *datamodel.SessionMessage
	TemplateName *string
}

// UpdateTemplate 更新当前使用的回复模板。
func (c *SessionContext) UpdateTemplate(name string) {
	c.TemplateName = &name
}

// BotChatSession 是聊天会话的内存视图。
//
// 对应 Python：chat_manager.BotChatSession（继承 MaiChatSession 并附加 RoutedSession 字段）。
type BotChatSession struct {
	SessionID string
	Platform  string
	AccountID string
	Scope     string

	UserID       string
	UserNickname string
	UserCardname string

	GroupID   string
	GroupName string

	CreatedTimestamp    time.Time
	LastActiveTimestamp time.Time

	Context      *SessionContext
	AcceptFormat []string
}

// IsGroupSession 返回是否群聊会话。
func (s *BotChatSession) IsGroupSession() bool { return s.GroupID != "" }

// CheckTypes 检查消息是否符合可接受类型列表。
func (s *BotChatSession) CheckTypes(types []string) bool {
	for _, t := range types {
		found := false
		for _, accept := range s.AcceptFormat {
			if accept == t {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// UpdateActiveTime 更新最后活跃时间。
func (s *BotChatSession) UpdateActiveTime() { s.LastActiveTimestamp = time.Now() }

// SetContext 设置会话上下文。
func (s *BotChatSession) SetContext(message *datamodel.SessionMessage) {
	s.Context = &SessionContext{Message: message}
}

// TargetID 返回会话目标 ID（群聊为群号，私聊为用户号）。
func (s *BotChatSession) TargetID() string {
	if s.IsGroupSession() {
		return s.GroupID
	}
	return s.UserID
}

// sessionFromDB 把数据库记录转换为内存会话。
func sessionFromDB(record *db.ChatSession) *BotChatSession {
	session := &BotChatSession{
		SessionID:        record.SessionID,
		Platform:         record.Platform,
		CreatedTimestamp: record.CreatedTimestamp,
	}
	if record.AccountID != nil {
		session.AccountID = *record.AccountID
	}
	if record.Scope != nil {
		session.Scope = *record.Scope
	}
	if record.UserID != nil {
		session.UserID = *record.UserID
	}
	if record.UserNickname != nil {
		session.UserNickname = *record.UserNickname
	}
	if record.UserCardname != nil {
		session.UserCardname = *record.UserCardname
	}
	if record.GroupID != nil {
		session.GroupID = *record.GroupID
	}
	if record.GroupName != nil {
		session.GroupName = *record.GroupName
	}
	if record.LastActiveTimestamp != nil {
		session.LastActiveTimestamp = *record.LastActiveTimestamp
	}
	return session
}

// toDB 把内存会话转换为数据库记录。
func (s *BotChatSession) toDB() *db.ChatSession {
	record := &db.ChatSession{
		SessionID:        s.SessionID,
		Platform:         s.Platform,
		CreatedTimestamp: s.CreatedTimestamp,
	}
	lastActive := s.LastActiveTimestamp
	record.LastActiveTimestamp = &lastActive
	record.AccountID = optionalString(s.AccountID)
	record.Scope = optionalString(s.Scope)
	record.UserID = optionalString(s.UserID)
	record.UserNickname = optionalString(s.UserNickname)
	record.UserCardname = optionalString(s.UserCardname)
	record.GroupID = optionalString(s.GroupID)
	record.GroupName = optionalString(s.GroupName)
	return record
}

func optionalString(v string) *string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	trimmed := strings.TrimSpace(v)
	return &trimmed
}

func normalizeIdentityText(v string) string { return strings.TrimSpace(v) }

func normalizeRouteValue(v string) string { return strings.TrimSpace(v) }

// ChatManager 负责管理所有聊天会话。
//
// 对应 Python：chat_manager.ChatManager。
type ChatManager struct {
	mu           sync.RWMutex
	sessions     map[string]*BotChatSession
	lastMessages map[string]*datamodel.SessionMessage
	resolver     RouteResolver
	log          *logger.Logger
}

// NewChatManager 创建聊天管理器。
func NewChatManager(resolver RouteResolver) *ChatManager {
	if resolver == nil {
		resolver = DefaultRouteResolver{}
	}
	return &ChatManager{
		sessions:     make(map[string]*BotChatSession),
		lastMessages: make(map[string]*datamodel.SessionMessage),
		resolver:     resolver,
		log:          logger.Get("chat_manager"),
	}
}

// Initialize 从数据库加载全部会话记录到内存。
func (m *ChatManager) Initialize(ctx context.Context) error {
	m.mu.Lock()
	m.sessions = make(map[string]*BotChatSession)
	m.mu.Unlock()
	if err := m.loadAllSessionsFromDB(ctx); err != nil {
		m.mu.Lock()
		m.sessions = make(map[string]*BotChatSession)
		m.mu.Unlock()
		return err
	}
	m.mu.RLock()
	count := len(m.sessions)
	m.mu.RUnlock()
	m.log.Debugf("已加载 %d 个会话记录到内存中", count)
	return nil
}

// GetOrCreateSession 获取会话，不存在时创建；等价于 Python 的
// get_or_create_session（数据库访问同步完成，由调用方决定是否放入 goroutine）。
func (m *ChatManager) GetOrCreateSession(
	ctx context.Context, platform, userID, groupID, accountID, scope string,
) (*BotChatSession, error) {
	sessionID, err := datamodel.CalculateSessionID(platform, userID, groupID, accountID, scope)
	if err != nil {
		return nil, fmt.Errorf("计算会话 ID 失败: %w", err)
	}

	m.mu.Lock()
	if session, ok := m.sessions[sessionID]; ok {
		m.mu.Unlock()
		return m.refreshExisting(ctx, session, accountID, scope)
	}
	lastMessage := m.lastMessages[sessionID]
	m.mu.Unlock()

	// 内存没有就到数据库查找。
	gdb, err := db.Get()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	var record db.ChatSession
	findErr := gdb.WithContext(ctx).Where("session_id = ?", sessionID).Limit(1).First(&record).Error
	if findErr == nil {
		session := sessionFromDB(&record)
		m.mu.Lock()
		defer m.mu.Unlock()
		if lastMessage != nil {
			session.SetContext(lastMessage)
		}
		routeChanged := m.applyRouteMetadata(session, accountID, scope)
		identityChanged := false
		if lastMessage != nil {
			identityChanged = m.updateSessionIdentity(session, lastMessage)
		}
		if routeChanged || identityChanged {
			if err := m.saveSessionLocked(ctx, session); err != nil {
				return nil, err
			}
		}
		m.sessions[session.SessionID] = session
		return session, nil
	} else if !db.IsNotFound(findErr) {
		return nil, fmt.Errorf("从数据库获取会话时发生错误: %w", findErr)
	}

	// 都没有就创建新的。
	session := &BotChatSession{
		SessionID:           sessionID,
		Platform:            platform,
		AccountID:           normalizeRouteValue(accountID),
		Scope:               normalizeRouteValue(scope),
		UserID:              userID,
		GroupID:             groupID,
		CreatedTimestamp:    time.Now(),
		LastActiveTimestamp: time.Now(),
	}
	if userID == "" || groupID != "" {
		// 群聊不保存最近发言人的用户信息。
		session.UserID = ""
	}

	m.mu.Lock()
	if lastMessage != nil {
		session.SetContext(lastMessage)
		m.updateSessionIdentity(session, lastMessage)
	}
	m.sessions[session.SessionID] = session
	err = m.saveSessionLocked(ctx, session)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return session, nil
}

// refreshExisting 刷新已存在会话：路由元数据、活跃时间与身份信息。
func (m *ChatManager) refreshExisting(ctx context.Context, session *BotChatSession, accountID, scope string) (*BotChatSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	routeChanged := m.applyRouteMetadata(session, accountID, scope)
	session.UpdateActiveTime()
	identityChanged := false
	if lastMessage, ok := m.lastMessages[session.SessionID]; ok {
		identityChanged = m.updateSessionIdentity(session, lastMessage)
	}
	if routeChanged || identityChanged {
		if err := m.saveSessionLocked(ctx, session); err != nil {
			return nil, err
		}
	}
	return session, nil
}

// RegisterMessage 记录最近消息并刷新会话身份。
//
// 对应 Python：ChatManager.register_message。
func (m *ChatManager) RegisterMessage(ctx context.Context, message *datamodel.SessionMessage) error {
	if message == nil {
		return fmt.Errorf("消息为空，无法注册")
	}
	if strings.TrimSpace(message.Platform) == "" {
		return fmt.Errorf("消息缺少平台信息")
	}
	routeKey := m.resolver.ResolveMessage(message)
	groupID := ""
	if message.MessageInfo.GroupInfo != nil {
		groupID = message.MessageInfo.GroupInfo.GroupID
	}
	sessionID, err := datamodel.CalculateSessionID(
		message.Platform, message.MessageInfo.UserInfo.UserID, groupID, routeKey.AccountID, routeKey.Scope,
	)
	if err != nil {
		return fmt.Errorf("计算会话 ID 失败: %w", err)
	}
	message.SessionID = sessionID

	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastMessages[sessionID] = message
	if session, ok := m.sessions[sessionID]; ok {
		if m.updateSessionIdentity(session, message) {
			if err := m.saveSessionLocked(ctx, session); err != nil {
				return err
			}
		}
	}
	return nil
}

// updateSessionIdentity 用真实入站消息补齐聊天流展示身份，群聊不保存最近发言人的用户信息。
//
// 对应 Python：ChatManager._update_session_identity。
func (m *ChatManager) updateSessionIdentity(session *BotChatSession, message *datamodel.SessionMessage) bool {
	changed := false
	groupInfo := message.MessageInfo.GroupInfo
	userInfo := message.MessageInfo.UserInfo

	if groupInfo != nil {
		// 群名为空表示适配器未知，不覆盖聊天流已记录的名称。
		if groupName := normalizeIdentityText(groupInfo.GroupName); groupName != "" && session.GroupName != groupName {
			session.GroupName = groupName
			changed = true
		}
		if session.UserID != "" {
			session.UserID = ""
			changed = true
		}
		if session.UserNickname != "" {
			session.UserNickname = ""
			changed = true
		}
		if session.UserCardname != "" {
			session.UserCardname = ""
			changed = true
		}
		return changed
	}

	userNickname := normalizeIdentityText(userInfo.UserNickname)
	userCardname := ""
	if userInfo.UserCardname != nil {
		userCardname = normalizeIdentityText(*userInfo.UserCardname)
	}
	if userNickname != "" && session.UserNickname != userNickname {
		session.UserNickname = userNickname
		changed = true
	}
	if userCardname != session.UserCardname {
		session.UserCardname = userCardname
		changed = true
	}
	return changed
}

// applyRouteMetadata 在会话缺少路由元数据时补齐。
//
// 对应 Python：ChatManager._apply_route_metadata。
func (m *ChatManager) applyRouteMetadata(session *BotChatSession, accountID, scope string) bool {
	changed := false
	if normalized := normalizeRouteValue(accountID); normalized != "" && normalizeRouteValue(session.AccountID) == "" {
		session.AccountID = normalized
		changed = true
	}
	if normalized := normalizeRouteValue(scope); normalized != "" && normalizeRouteValue(session.Scope) == "" {
		session.Scope = normalized
		changed = true
	}
	return changed
}

// LoadAllSessionsFromDB 重新从数据库加载全部会话记录。
func (m *ChatManager) LoadAllSessionsFromDB(ctx context.Context) error { return m.Initialize(ctx) }

func (m *ChatManager) loadAllSessionsFromDB(ctx context.Context) error {
	gdb, err := db.Get()
	if err != nil {
		return fmt.Errorf("获取数据库连接失败: %w", err)
	}
	var records []db.ChatSession
	if err := gdb.WithContext(ctx).Find(&records).Error; err != nil {
		return fmt.Errorf("从数据库加载会话记录时发生错误: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range records {
		session := sessionFromDB(&records[i])
		if lastMessage, ok := m.lastMessages[session.SessionID]; ok {
			session.SetContext(lastMessage)
		}
		m.sessions[session.SessionID] = session
	}
	return nil
}

// SaveAllSessions 将内存中的全部会话记录保存到数据库。
func (m *ChatManager) SaveAllSessions(ctx context.Context) error {
	m.mu.Lock()
	sessions := make([]*BotChatSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.mu.Unlock()

	for _, session := range sessions {
		if err := m.saveSession(ctx, session); err != nil {
			return err
		}
	}
	return nil
}

// RunPeriodicSave 定期保存会话记录，对应 Python regularly_save_sessions。
func (m *ChatManager) RunPeriodicSave(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.SaveAllSessions(ctx); err != nil {
				m.log.Errorf("定期保存会话记录时发生错误: %v", err)
			}
		}
	}
}

func (m *ChatManager) saveSession(ctx context.Context, session *BotChatSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saveSessionLocked(ctx, session)
}

// saveSessionLocked 保存会话；调用方必须已持有写锁。
func (m *ChatManager) saveSessionLocked(ctx context.Context, session *BotChatSession) error {
	gdb, err := db.Get()
	if err != nil {
		return fmt.Errorf("获取数据库连接失败: %w", err)
	}
	record := session.toDB()
	var existing db.ChatSession
	findErr := gdb.WithContext(ctx).Where("session_id = ?", session.SessionID).Limit(1).First(&existing).Error
	if findErr == nil {
		record.ID = existing.ID
		if err := gdb.WithContext(ctx).Model(&db.ChatSession{}).Where("id = ?", existing.ID).Updates(map[string]any{
			"created_timestamp":     record.CreatedTimestamp,
			"last_active_timestamp": record.LastActiveTimestamp,
			"user_id":               record.UserID,
			"user_nickname":         record.UserNickname,
			"user_cardname":         record.UserCardname,
			"group_id":              record.GroupID,
			"group_name":            record.GroupName,
			"account_id":            record.AccountID,
			"scope":                 record.Scope,
		}).Error; err != nil {
			return fmt.Errorf("更新会话记录失败: %w", err)
		}
		return nil
	}
	if !db.IsNotFound(findErr) {
		return fmt.Errorf("查询会话记录失败: %w", findErr)
	}
	if err := gdb.WithContext(ctx).Create(record).Error; err != nil {
		return fmt.Errorf("创建会话记录失败: %w", err)
	}
	return nil
}

// GetSessionBySessionID 根据会话 ID 获取会话。
//
// 对应 Python：ChatManager.get_session_by_session_id。
func (m *ChatManager) GetSessionBySessionID(sessionID string) (*BotChatSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[sessionID]
	if !ok {
		return nil, false
	}
	if lastMessage, ok := m.lastMessages[sessionID]; ok {
		session.SetContext(lastMessage)
	}
	return session, true
}

// GetExistingSessionBySessionID 获取已存在的真实会话，内存未命中时从数据库加载。
//
// 对应 Python：ChatManager.get_existing_session_by_session_id。
func (m *ChatManager) GetExistingSessionBySessionID(ctx context.Context, sessionID string) (*BotChatSession, error) {
	normalized := strings.TrimSpace(sessionID)
	if normalized == "" {
		return nil, nil
	}
	if session, ok := m.GetSessionBySessionID(normalized); ok {
		return session, nil
	}

	gdb, err := db.Get()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	var record db.ChatSession
	findErr := gdb.WithContext(ctx).Where("session_id = ?", normalized).Limit(1).First(&record).Error
	if db.IsNotFound(findErr) {
		return nil, nil
	}
	if findErr != nil {
		return nil, fmt.Errorf("从数据库获取已有会话失败: %w", findErr)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	session := sessionFromDB(&record)
	if lastMessage, ok := m.lastMessages[session.SessionID]; ok {
		session.SetContext(lastMessage)
	}
	m.sessions[session.SessionID] = session
	return session, nil
}

// GetSessionByInfo 根据平台、用户 ID 和群 ID 获取对应的会话。
//
// 对应 Python：ChatManager.get_session_by_info。
func (m *ChatManager) GetSessionByInfo(platform, userID, groupID, accountID, scope string) (*BotChatSession, bool) {
	sessionID, err := datamodel.CalculateSessionID(platform, userID, groupID, accountID, scope)
	if err != nil {
		return nil, false
	}
	return m.GetSessionBySessionID(sessionID)
}

// GetSessionName 根据会话 ID 获取会话名称。
//
// 对应 Python：ChatManager.get_session_name。
func (m *ChatManager) GetSessionName(sessionID string) string {
	session, ok := m.GetSessionBySessionID(sessionID)
	if !ok {
		return ""
	}
	if session.IsGroupSession() {
		if session.GroupName != "" {
			return session.GroupName
		}
		if session.Context != nil && session.Context.Message != nil &&
			session.Context.Message.MessageInfo.GroupInfo != nil {
			return session.Context.Message.MessageInfo.GroupInfo.GroupName
		}
		return ""
	}
	if session.UserNickname != "" {
		return session.UserNickname + "的私聊"
	}
	if session.Context != nil && session.Context.Message != nil {
		nickname := session.Context.Message.MessageInfo.UserInfo.UserNickname
		if nickname != "" {
			return nickname + "的私聊"
		}
	}
	return ""
}

// GetNamedSessionOptions 返回可供交互选择的聊天名称与真实会话 ID 映射。
//
// 对应 Python：ChatManager.get_named_session_options。
func (m *ChatManager) GetNamedSessionOptions(excludedPlatforms map[string]struct{}) map[string]string {
	normalizedExcluded := make(map[string]struct{}, len(excludedPlatforms))
	for platform := range excludedPlatforms {
		if trimmed := strings.TrimSpace(platform); trimmed != "" {
			normalizedExcluded[trimmed] = struct{}{}
		}
	}

	m.mu.RLock()
	sessions := make([]*BotChatSession, 0, len(m.sessions))
	for _, session := range m.sessions {
		sessions = append(sessions, session)
	}
	m.mu.RUnlock()

	type named struct {
		name    string
		session *BotChatSession
	}
	namedSessions := make([]named, 0, len(sessions))
	nameCounts := make(map[string]int)
	for _, session := range sessions {
		if _, excluded := normalizedExcluded[session.Platform]; excluded {
			continue
		}
		name := m.GetSessionName(session.SessionID)
		if name == "" {
			continue
		}
		namedSessions = append(namedSessions, named{name: name, session: session})
		nameCounts[name]++
	}

	sort.SliceStable(namedSessions, func(i, j int) bool {
		if namedSessions[i].name != namedSessions[j].name {
			return namedSessions[i].name < namedSessions[j].name
		}
		if namedSessions[i].session.Platform != namedSessions[j].session.Platform {
			return namedSessions[i].session.Platform < namedSessions[j].session.Platform
		}
		return namedSessions[i].session.SessionID < namedSessions[j].session.SessionID
	})

	options := make(map[string]string, len(namedSessions))
	for _, item := range namedSessions {
		label := item.name
		if nameCounts[item.name] > 1 {
			label = fmt.Sprintf("%s [%s:%s]", item.name, item.session.Platform, item.session.TargetID())
		}
		if _, exists := options[label]; exists {
			label = fmt.Sprintf("%s [%s]", label, item.session.SessionID)
		}
		options[label] = item.session.SessionID
	}
	return options
}

// ResolveSessionsByTarget 按平台、目标 ID 与聊天类型解析已存在的真实聊天流。
//
// 对应 Python：ChatManager.resolve_sessions_by_target。
// 业务模块不应自行重新计算 session_id，因为真实会话 ID 可能包含 account_id、scope。
func (m *ChatManager) ResolveSessionsByTarget(ctx context.Context, platform, targetID, chatType string) ([]*BotChatSession, error) {
	normalizedPlatform := strings.TrimSpace(platform)
	normalizedTargetID := strings.TrimSpace(targetID)
	normalizedChatType := strings.TrimSpace(chatType)
	if normalizedPlatform == "" || normalizedTargetID == "" {
		return nil, nil
	}
	switch normalizedChatType {
	case "group", "private":
	default:
		return nil, nil
	}

	matched := make(map[string]*BotChatSession)

	m.mu.RLock()
	for sessionID, session := range m.sessions {
		if m.sessionMatchesTarget(session, normalizedPlatform, normalizedChatType, normalizedTargetID) {
			matched[sessionID] = session
		}
	}
	m.mu.RUnlock()

	gdb, err := db.Get()
	if err != nil {
		return nil, fmt.Errorf("获取数据库连接失败: %w", err)
	}
	var records []db.ChatSession
	if err := gdb.WithContext(ctx).Where("platform = ?", normalizedPlatform).Find(&records).Error; err != nil {
		m.log.Errorf("按目标解析聊天流失败: platform=%s target_id=%s chat_type=%s error=%v",
			normalizedPlatform, normalizedTargetID, normalizedChatType, err)
		return listSessions(matched), nil
	}

	m.mu.Lock()
	for i := range records {
		record := &records[i]
		value := ""
		if normalizedChatType == "group" {
			if record.GroupID != nil {
				value = strings.TrimSpace(*record.GroupID)
			}
		} else if record.UserID != nil {
			value = strings.TrimSpace(*record.UserID)
		}
		if value != normalizedTargetID {
			continue
		}
		if _, ok := matched[record.SessionID]; ok {
			continue
		}
		session := sessionFromDB(record)
		if lastMessage, ok := m.lastMessages[session.SessionID]; ok {
			session.SetContext(lastMessage)
		}
		m.sessions[session.SessionID] = session
		matched[session.SessionID] = session
	}
	m.mu.Unlock()

	return listSessions(matched), nil
}

// ResolveSessionIDsByTarget 按平台、目标 ID 与聊天类型解析已存在的真实聊天流 ID。
func (m *ChatManager) ResolveSessionIDsByTarget(ctx context.Context, platform, targetID, chatType string) (map[string]struct{}, error) {
	sessions, err := m.ResolveSessionsByTarget(ctx, platform, targetID, chatType)
	if err != nil {
		return nil, err
	}
	result := make(map[string]struct{}, len(sessions))
	for _, session := range sessions {
		result[session.SessionID] = struct{}{}
	}
	return result, nil
}

func (m *ChatManager) sessionMatchesTarget(session *BotChatSession, platform, chatType, targetID string) bool {
	if strings.TrimSpace(session.Platform) != platform {
		return false
	}
	if chatType == "group" {
		return strings.TrimSpace(session.GroupID) == targetID
	}
	return strings.TrimSpace(session.UserID) == targetID
}

func listSessions(source map[string]*BotChatSession) []*BotChatSession {
	out := make([]*BotChatSession, 0, len(source))
	for _, session := range source {
		out = append(out, session)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// AdjustTalkFrequency / 其他业务钩子通过接口注入，避免本包依赖 maisaka。
// 这里仅保留会话查询能力。
