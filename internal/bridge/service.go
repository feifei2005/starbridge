package bridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"starbridge/internal/config"
	"starbridge/internal/mapping"
	"starbridge/internal/mirai"
	"starbridge/internal/qqapi"
)

type QQClient interface {
	SendGroup(context.Context, string, qqapi.SendRequest) (qqapi.SendResponse, error)
	SendUser(context.Context, string, qqapi.SendRequest) (qqapi.SendResponse, error)
	UploadGroupImage(context.Context, string, qqapi.MediaSource) (string, error)
	UploadUserImage(context.Context, string, qqapi.MediaSource) (string, error)
	SetMemberMute(context.Context, string, []qqapi.SetMemberMuteState) error
	GroupBotState(context.Context, string) (qqapi.GroupBotState, error)
}

type BotProvider func() (qqapi.BotUser, bool)

type stagedImage struct {
	data     []byte
	filename string
	expires  time.Time
}

type Service struct {
	cfg              config.Config
	store            *mapping.Store
	client           QQClient
	botProvider      BotProvider
	gatewayConnected func() bool
	tracker          *messageTracker
	dedup            *deduplicator
	log              *slog.Logger

	mu             sync.RWMutex
	publisher      func(any)
	staged         map[string]stagedImage
	pendingRebinds map[string]pendingRebind
}

func NewService(
	cfg config.Config,
	store *mapping.Store,
	client QQClient,
	botProvider BotProvider,
	gatewayConnected func() bool,
	logger *slog.Logger,
) (*Service, error) {
	if store == nil || client == nil {
		return nil, fmt.Errorf("bridge requires mapping store and QQ client")
	}
	if botProvider == nil {
		botProvider = func() (qqapi.BotUser, bool) { return qqapi.BotUser{}, false }
	}
	if gatewayConnected == nil {
		gatewayConnected = func() bool { return false }
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		cfg:              cfg,
		store:            store,
		client:           client,
		botProvider:      botProvider,
		gatewayConnected: gatewayConnected,
		tracker:          newMessageTracker(70 * time.Minute),
		dedup:            newDeduplicator(10 * time.Minute),
		log:              logger,
		staged:           make(map[string]stagedImage),
		pendingRebinds:   make(map[string]pendingRebind),
	}, nil
}

// preview 截取字符串前 n 个字符，超出加省略号，用于日志打印消息内容。
func preview(s string, n int) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "..."
}

func (s *Service) SetPublisher(publisher func(any)) {
	s.mu.Lock()
	s.publisher = publisher
	s.mu.Unlock()
}

func (s *Service) HandleGateway(ctx context.Context, payload qqapi.GatewayPayload) error {
	switch payload.T {
	case "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE":
		var event qqapi.MessageEvent
		if err := json.Unmarshal(payload.D, &event); err != nil {
			return fmt.Errorf("decode QQ group message: %w", err)
		}
		key := firstNonEmpty(payload.ID, event.ID)
		if !s.dedup.First(key) {
			return nil
		}
		err := s.handleGroupMessage(ctx, event, payload.T == "GROUP_AT_MESSAGE_CREATE")
		if err != nil {
			s.dedup.Forget(key)
		}
		return err
	case "C2C_MESSAGE_CREATE":
		var event qqapi.MessageEvent
		if err := json.Unmarshal(payload.D, &event); err != nil {
			return fmt.Errorf("decode QQ C2C message: %w", err)
		}
		key := firstNonEmpty(payload.ID, event.ID)
		if !s.dedup.First(key) {
			return nil
		}
		err := s.handleFriendMessage(ctx, event)
		if err != nil {
			s.dedup.Forget(key)
		}
		return err
	case "GROUP_ADD_ROBOT":
		var event qqapi.GroupRobotEvent
		if err := json.Unmarshal(payload.D, &event); err != nil {
			return fmt.Errorf("decode QQ group add robot event: %w", err)
		}
		group, _, err := s.store.ObserveGroup(event.GroupOpenID, "")
		if err != nil {
			return err
		}
		s.log.Info("机器人被加入群聊，可用 /绑定群 建立映射",
			"group_openid", event.GroupOpenID,
			"legacy_id", group.LegacyID,
			"operator_openid", event.OpMemberOpenID)
		return nil
	case "GROUP_DEL_ROBOT":
		var event qqapi.GroupRobotEvent
		if err := json.Unmarshal(payload.D, &event); err != nil {
			return fmt.Errorf("decode QQ group del robot event: %w", err)
		}
		// 机器人已不在群里，群身份回归未知，避免继续按管理员尝试 @全体成员。
		if _, err := s.store.SetBotPermission(event.GroupOpenID, "MEMBER"); err != nil {
			s.log.Warn("重置机器人群权限失败", "group_openid", event.GroupOpenID, "error", err)
		}
		s.log.Warn("机器人被移出群聊", "group_openid", event.GroupOpenID, "operator_openid", event.OpMemberOpenID)
		return nil
	case "GROUP_MSG_RECEIVE", "GROUP_MSG_REJECT":
		var event qqapi.GroupPushStateEvent
		if err := json.Unmarshal(payload.D, &event); err != nil {
			return fmt.Errorf("decode QQ group push state event: %w", err)
		}
		state := "关闭"
		if payload.T == "GROUP_MSG_RECEIVE" {
			state = "开启"
		}
		s.log.Info("群管理员"+state+"了机器人主动消息推送",
			"group_openid", event.GroupOpenID, "operator_openid", event.OpMemberOpenID)
		return nil
	case "C2C_MSG_RECEIVE", "C2C_MSG_REJECT":
		var event qqapi.C2CPushStateEvent
		if err := json.Unmarshal(payload.D, &event); err != nil {
			return fmt.Errorf("decode QQ c2c push state event: %w", err)
		}
		state := "关闭"
		if payload.T == "C2C_MSG_RECEIVE" {
			state = "开启"
		}
		s.log.Info("用户"+state+"了机器人主动消息推送", "openid", event.OpenID)
		return nil
	case "FRIEND_ADD", "FRIEND_DEL":
		s.log.Info("机器人好友关系变化", "event", payload.T, "payload", preview(string(payload.D), 200))
		return nil
	default:
		return nil
	}
}

func (s *Service) handleGroupMessage(ctx context.Context, event qqapi.MessageEvent, ensureBotAt bool) error {
	groupOpenID := event.GroupOpenID
	memberOpenID := firstNonEmpty(event.Author.MemberOpenID, event.Author.ID)
	s.log.Info("收到群消息",
		"group_openid", groupOpenID,
		"member_openid", memberOpenID,
		"member_name", event.Author.Username,
		"content", preview(event.Content, 50),
	)
	if groupOpenID == "" || memberOpenID == "" || event.ID == "" {
		return fmt.Errorf("QQ group message is missing group, member, or message openid")
	}
	group, _, err := s.store.ObserveGroup(groupOpenID, "")
	if err != nil {
		return err
	}
	member, err := s.store.ObserveMember(
		groupOpenID,
		memberOpenID,
		event.Author.UnionOpenID,
		event.Author.Username,
		event.Author.MemberRole,
	)
	if err != nil {
		return err
	}
	if handled, err := s.handleGroupBindingCommand(ctx, event, group, member); handled {
		return err
	}
	if !group.Configured && !s.cfg.Behavior.AcceptUnmappedGroups {
		s.log.Info("群未配置，丢弃事件（回填 mappings.groups 后重启生效）",
			"group_openid", groupOpenID, "legacy_id", group.LegacyID)
		return nil
	}
	s.log.Info("投递群消息到 StarBot",
		"group_openid", groupOpenID, "legacy_id", group.LegacyID, "member_legacy_id", member.LegacyID)

	localMessageID := s.tracker.TrackIncoming(event.ID, "group", groupOpenID)
	elements, err := s.incomingGroupElements(event, group, ensureBotAt)
	if err != nil {
		return err
	}
	messageChain := []any{sourceElement(localMessageID, event.Timestamp)}
	messageChain = append(messageChain, elements...)
	s.publish(map[string]any{
		"type":         "GroupMessage",
		"messageChain": messageChain,
		"sender":       s.memberObject(member, group),
	})
	return nil
}

func (s *Service) handleFriendMessage(ctx context.Context, event qqapi.MessageEvent) error {
	userOpenID := firstNonEmpty(event.Author.UserOpenID, event.Author.ID)
	s.log.Info("收到私聊消息",
		"user_openid", userOpenID,
		"user_name", event.Author.Username,
		"content", preview(event.Content, 50),
	)
	if userOpenID == "" || event.ID == "" {
		return fmt.Errorf("QQ C2C message is missing user or message openid")
	}
	user, err := s.store.ObserveUser(userOpenID, event.Author.UnionOpenID, event.Author.Username)
	if err != nil {
		return err
	}
	if handled, err := s.handleUserBindingCommand(ctx, event, user); handled {
		return err
	}
	s.log.Info("投递私聊消息到 StarBot",
		"user_openid", userOpenID, "legacy_id", user.LegacyID)
	localMessageID := s.tracker.TrackIncoming(event.ID, "user", userOpenID)
	messageChain := []any{sourceElement(localMessageID, event.Timestamp)}
	if event.Content != "" {
		messageChain = append(messageChain, map[string]any{"type": "Plain", "text": html.UnescapeString(event.Content)})
	}
	messageChain = append(messageChain, attachmentElements(event.Attachments)...)
	s.publish(map[string]any{
		"type":         "FriendMessage",
		"messageChain": messageChain,
		"sender":       friendObject(user),
	})
	return nil
}

func (s *Service) incomingGroupElements(event qqapi.MessageEvent, group mapping.Group, ensureBotAt bool) ([]any, error) {
	bot, _ := s.botProvider()
	mentionByID := make(map[string]qqapi.Mention)
	for _, mention := range event.Mentions {
		mentionByID[mention.ID] = mention
		if mention.MemberOpenID != "" {
			mentionByID[mention.MemberOpenID] = mention
		}
		if mention.Bot || mention.IsYou || mention.MemberOpenID == "" {
			continue
		}
		if _, err := s.store.ObserveMember(group.OpenID, mention.MemberOpenID, "", mention.Username, "member"); err != nil {
			return nil, err
		}
	}

	content := event.Content
	var elements []any
	hasBotAt := false
	for _, token := range splitMentions(content) {
		if token.openID == "" {
			if token.text != "" {
				elements = append(elements, map[string]any{"type": "Plain", "text": html.UnescapeString(token.text)})
			}
			continue
		}
		mention := mentionByID[token.openID]
		if token.openID == bot.ID || mention.Bot || mention.IsYou {
			elements = append(elements, map[string]any{"type": "At", "target": s.cfg.Mirai.Account, "display": firstNonEmpty(mention.Username, bot.Username)})
			hasBotAt = true
			continue
		}
		memberOpenID := firstNonEmpty(mention.MemberOpenID, token.openID)
		if member, ok := s.store.MemberByOpenID(group.OpenID, memberOpenID); ok {
			elements = append(elements, map[string]any{"type": "At", "target": member.LegacyID, "display": firstNonEmpty(mention.Username, member.Nickname)})
		} else {
			elements = append(elements, map[string]any{"type": "Plain", "text": "@" + firstNonEmpty(mention.Username, token.openID)})
		}
	}
	if ensureBotAt {
		if !hasBotAt {
			elements = append([]any{map[string]any{"type": "At", "target": s.cfg.Mirai.Account, "display": bot.Username}}, elements...)
		}
		for index, element := range elements {
			plain, ok := element.(map[string]any)
			if !ok || plain["type"] != "Plain" {
				continue
			}
			plain["text"] = strings.TrimLeft(plain["text"].(string), " \t")
			elements[index] = plain
			break
		}
	}
	elements = append(elements, attachmentElements(event.Attachments)...)
	return elements, nil
}

type mentionToken struct {
	text   string
	openID string
}

func splitMentions(content string) []mentionToken {
	var result []mentionToken
	for len(content) > 0 {
		start := strings.Index(content, "<@")
		if start < 0 {
			result = append(result, mentionToken{text: content})
			break
		}
		if start > 0 {
			result = append(result, mentionToken{text: content[:start]})
		}
		end := strings.IndexByte(content[start:], '>')
		if end < 0 {
			result = append(result, mentionToken{text: content[start:]})
			break
		}
		end += start
		openID := strings.TrimPrefix(content[start+2:end], "!")
		if openID == "" || strings.ContainsAny(openID, " \t\r\n") {
			result = append(result, mentionToken{text: content[start : end+1]})
		} else {
			result = append(result, mentionToken{openID: openID})
		}
		content = content[end+1:]
	}
	return result
}

func attachmentElements(attachments []qqapi.Attachment) []any {
	result := make([]any, 0, len(attachments))
	for _, attachment := range attachments {
		attachmentURL := attachment.URL
		if attachmentURL == "" {
			continue
		}
		if !strings.Contains(attachmentURL, "://") {
			attachmentURL = "https://" + attachmentURL
		}
		if strings.HasPrefix(strings.ToLower(attachment.ContentType), "image/") {
			result = append(result, map[string]any{
				"type":    "Image",
				"imageId": attachment.Filename,
				"url":     attachmentURL,
			})
		} else {
			result = append(result, map[string]any{
				"type": "Plain",
				"text": fmt.Sprintf("[附件: %s] %s", firstNonEmpty(attachment.Filename, "文件"), attachmentURL),
			})
		}
	}
	return result
}

func sourceElement(id int64, timestamp string) map[string]any {
	parsed, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		parsed = time.Now()
	}
	return map[string]any{"type": "Source", "id": id, "time": parsed.Format(time.RFC3339)}
}

func (s *Service) groupObject(group mapping.Group) map[string]any {
	return map[string]any{
		"id":         group.LegacyID,
		"name":       group.Name,
		"permission": s.botPermission(group),
	}
}

// botPermission 返回机器人在该群的身份。优先用 bot_state 同步下来的真实身份，
// 其次是 /设置机器人权限 声明的值，最后回落到配置默认值。
func (s *Service) botPermission(group mapping.Group) string {
	if permission := strings.ToUpper(strings.TrimSpace(group.BotPermission)); permission != "" {
		return permission
	}
	if permission := strings.ToUpper(strings.TrimSpace(s.cfg.Behavior.BotPermission)); permission != "" {
		return permission
	}
	return "MEMBER"
}

// permissionFromRole 把 bot_state.member_role 映射成 Mirai 的 permission 文案。
// 未知取值返回 false，调用方据此跳过，避免把已有声明误降级。
func permissionFromRole(role string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner":
		return "OWNER", true
	case "admin", "administrator":
		return "ADMINISTRATOR", true
	case "member":
		return "MEMBER", true
	default:
		return "", false
	}
}

// SyncGroupBotPermissions 用官方 bot_state 校准每个已绑定群的机器人身份。
// 早期只能靠群管理员 /设置机器人权限 手动声明，没声明的群会回落到配置默认 MEMBER；
// 于是机器人在 QQ 侧明明是管理员，StarBot 仍会剥掉 AtAll 并降级成 @指定成员。
func (s *Service) SyncGroupBotPermissions(ctx context.Context) {
	groups := s.store.ConfiguredGroups()
	if len(groups) == 0 {
		return
	}
	updated, failed := 0, 0
	for i, group := range groups {
		if i > 0 {
			// 官方 bot_state 有频率限制，逐个之间留一点间隔。
			time.Sleep(150 * time.Millisecond)
		}
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		state, err := s.client.GroupBotState(callCtx, group.OpenID)
		cancel()
		if err != nil {
			failed++
			s.log.Warn("查询机器人群身份失败",
				"target", group.LegacyID, "group_openid", group.OpenID, "error", err)
			continue
		}
		permission, ok := permissionFromRole(state.MemberRole)
		if !ok {
			s.log.Warn("bot_state 返回未知的 member_role，跳过",
				"target", group.LegacyID, "member_role", state.MemberRole)
			continue
		}
		if strings.EqualFold(strings.TrimSpace(group.BotPermission), permission) {
			continue
		}
		if _, err := s.store.SetBotPermission(group.OpenID, permission); err != nil {
			failed++
			s.log.Warn("写入机器人群身份失败",
				"target", group.LegacyID, "group_openid", group.OpenID, "error", err)
			continue
		}
		updated++
		s.log.Info("按官方 bot_state 校正机器人群身份",
			"target", group.LegacyID,
			"group_openid", group.OpenID,
			"member_role", state.MemberRole,
			"permission", permission,
			"previous", firstNonEmpty(group.BotPermission, "(空)"))
	}
	s.log.Info("机器人群身份同步完成", "groups", len(groups), "updated", updated, "failed", failed)
}

func (s *Service) memberObject(member mapping.Member, group mapping.Group) map[string]any {
	lastSpeak := int64(0)
	if !member.LastSeen.IsZero() {
		lastSpeak = member.LastSeen.Unix()
	}
	return map[string]any{
		"id":                 member.LegacyID,
		"memberName":         member.Nickname,
		"permission":         firstNonEmpty(member.Permission, "MEMBER"),
		"specialTitle":       "",
		"joinTimestamp":      0,
		"lastSpeakTimestamp": lastSpeak,
		"mutetimeRemaining":  0,
		"group":              s.groupObject(group),
	}
}

func friendObject(user mapping.User) map[string]any {
	return map[string]any{"id": user.LegacyID, "nickname": user.Nickname, "remark": user.Nickname}
}

func (s *Service) publish(event any) {
	s.mu.RLock()
	publisher := s.publisher
	s.mu.RUnlock()
	if publisher != nil {
		publisher(event)
	}
}

func (s *Service) Execute(ctx context.Context, command string, content json.RawMessage) (any, *mirai.CommandError) {
	switch command {
	case "about":
		return map[string]any{"version": "2.7.0", "name": "StarBridge"}, nil
	case "groupList":
		groups := s.store.Groups(s.cfg.Behavior.AcceptUnmappedGroups)
		result := make([]any, 0, len(groups))
		for _, group := range groups {
			result = append(result, s.groupObject(group))
		}
		return result, nil
	case "friendList":
		users := s.store.Users(true)
		result := make([]any, 0, len(users))
		for _, user := range users {
			result = append(result, friendObject(user))
		}
		return result, nil
	case "memberInfo":
		return s.memberInfo(content)
	case "memberList":
		return s.memberList(content)
	case "sendGroupMessage":
		return s.sendMessage(ctx, "group", content)
	case "sendFriendMessage":
		return s.sendMessage(ctx, "user", content)
	case "botProfile":
		bot, _ := s.botProvider()
		return map[string]any{
			"nickname": firstNonEmpty(bot.Username, "StarBridge"),
			"email":    "",
			"age":      0,
			"level":    0,
			"sign":     "",
			"sex":      "UNKNOWN",
		}, nil
	case "mute":
		return s.muteMember(ctx, content, true)
	case "unmute":
		return s.muteMember(ctx, content, false)
	default:
		return nil, &mirai.CommandError{Code: 400, Message: "unsupported command: " + command}
	}
}

// maxMuteSeconds 是官方接口允许的最长禁言时间（30 天）。
const maxMuteSeconds = 30 * 24 * 60 * 60

// muteMember 把 Mirai 的 mute/unmute 映射到官方 restrict_chat_setting。
// 官方只允许操作普通成员，且要求机器人是该群管理员。
func (s *Service) muteMember(ctx context.Context, content json.RawMessage, mute bool) (any, *mirai.CommandError) {
	var request struct {
		Target   int64 `json:"target"`
		MemberID int64 `json:"memberId"`
		Time     int64 `json:"time"`
	}
	if err := json.Unmarshal(content, &request); err != nil {
		return nil, invalidArgument(err)
	}
	group, ok := s.store.GroupByLegacy(request.Target)
	if !ok {
		return nil, unknownTarget("group")
	}
	if request.MemberID == s.cfg.Mirai.Account {
		return nil, &mirai.CommandError{Code: 10, Message: "QQ 官方机器人无法禁言自己"}
	}
	member, ok := s.store.MemberByLegacy(request.Target, request.MemberID)
	if !ok {
		return nil, unknownTarget("member")
	}

	operation := qqapi.SetMemberMuteState{Op: "del", MemberOpenID: member.OpenID}
	if mute {
		if request.Time <= 0 {
			return nil, &mirai.CommandError{Code: 400, Message: "禁言时长必须为正整数（秒）"}
		}
		duration := request.Time
		if duration > maxMuteSeconds {
			duration = maxMuteSeconds
		}
		operation.Op = "add"
		operation.MuteExpireAt = time.Now().Add(time.Duration(duration) * time.Second).Format(time.RFC3339)
	}

	if err := s.client.SetMemberMute(ctx, group.OpenID, []qqapi.SetMemberMuteState{operation}); err != nil {
		s.log.Warn("设置群成员禁言失败",
			"group_legacy_id", group.LegacyID, "member_legacy_id", member.LegacyID, "mute", mute, "error", err)
		return nil, mapMuteError(err)
	}
	s.log.Info("群成员禁言状态已变更",
		"group_legacy_id", group.LegacyID,
		"member_legacy_id", member.LegacyID,
		"member_name", member.Nickname,
		"mute", mute,
		"seconds", request.Time,
	)
	return map[string]any{"code": 0, "msg": ""}, nil
}

// mapMuteError 把官方禁言的错误翻成 Mirai 的错误码，方便客户端区分"没权限"和"参数错"。
func mapMuteError(err error) *mirai.CommandError {
	var apiErr *qqapi.APIError
	if !errors.As(err, &apiErr) {
		return &mirai.CommandError{Code: 500, Message: err.Error()}
	}
	message := apiErr.Error()
	lower := strings.ToLower(apiErr.Message)
	switch {
	case apiErr.Code == 11703, strings.Contains(apiErr.Message, "不是群管理员"):
		return &mirai.CommandError{Code: 10, Message: "机器人不是群管理员，无法禁言：" + message}
	case strings.Contains(apiErr.Message, "普通成员"), strings.Contains(lower, "cannot operate"),
		strings.Contains(apiErr.Message, "管理员"), strings.Contains(apiErr.Message, "群主"):
		return &mirai.CommandError{Code: 10, Message: "只能禁言普通成员，不能操作群主/管理员/机器人：" + message}
	case apiErr.StatusCode == http.StatusForbidden:
		return &mirai.CommandError{Code: 10, Message: message}
	case apiErr.StatusCode == http.StatusBadRequest:
		return &mirai.CommandError{Code: 400, Message: message}
	default:
		return &mirai.CommandError{Code: 500, Message: message}
	}
}

func (s *Service) memberInfo(content json.RawMessage) (any, *mirai.CommandError) {
	var request struct {
		Target   int64 `json:"target"`
		MemberID int64 `json:"memberId"`
	}
	if err := json.Unmarshal(content, &request); err != nil {
		return nil, invalidArgument(err)
	}
	group, ok := s.store.GroupByLegacy(request.Target)
	if !ok {
		return nil, unknownTarget("group")
	}
	if request.MemberID == s.cfg.Mirai.Account {
		bot, _ := s.botProvider()
		return s.memberObject(mapping.Member{
			LegacyID:   s.cfg.Mirai.Account,
			Nickname:   firstNonEmpty(bot.Username, "StarBridge"),
			Permission: group.BotPermission,
		}, group), nil
	}
	member, ok := s.store.MemberByLegacy(group.LegacyID, request.MemberID)
	if !ok {
		return nil, unknownTarget("member")
	}
	return s.memberObject(member, group), nil
}

func (s *Service) memberList(content json.RawMessage) (any, *mirai.CommandError) {
	var request struct {
		Target int64 `json:"target"`
	}
	if err := json.Unmarshal(content, &request); err != nil {
		return nil, invalidArgument(err)
	}
	group, ok := s.store.GroupByLegacy(request.Target)
	if !ok {
		return nil, unknownTarget("group")
	}
	bot, _ := s.botProvider()
	result := []any{s.memberObject(mapping.Member{
		LegacyID:   s.cfg.Mirai.Account,
		Nickname:   firstNonEmpty(bot.Username, "StarBridge"),
		Permission: group.BotPermission,
	}, group)}
	members := make([]mapping.Member, 0, len(group.Members))
	for _, member := range group.Members {
		members = append(members, member)
	}
	sort.Slice(members, func(i, j int) bool { return members[i].LegacyID < members[j].LegacyID })
	for _, member := range members {
		result = append(result, s.memberObject(member, group))
	}
	return result, nil
}

func (s *Service) StageImage(_ string, filename string, data []byte) (any, *mirai.CommandError) {
	if len(data) == 0 {
		return nil, &mirai.CommandError{Code: 6, Message: "empty image"}
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, &mirai.CommandError{Code: 500, Message: err.Error()}
	}
	id := "starbridge-" + hex.EncodeToString(random)
	s.mu.Lock()
	s.cleanupStagedLocked()
	s.staged[id] = stagedImage{data: append([]byte(nil), data...), filename: filename, expires: time.Now().Add(10 * time.Minute)}
	s.mu.Unlock()
	return map[string]any{"imageId": id, "url": ""}, nil
}

func (s *Service) stagedImage(id string) (qqapi.MediaSource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupStagedLocked()
	image, ok := s.staged[id]
	if !ok {
		return qqapi.MediaSource{}, false
	}
	return qqapi.MediaSource{Data: append([]byte(nil), image.data...), Filename: image.filename}, true
}

func (s *Service) cleanupStagedLocked() {
	now := time.Now()
	for id, image := range s.staged {
		if now.After(image.expires) {
			delete(s.staged, id)
		}
	}
}

func (s *Service) Health() map[string]any {
	bot, botReady := s.botProvider()
	return map[string]any{
		"qq_gateway_connected": s.gatewayConnected(),
		"qq_bot_ready":         botReady,
		"qq_bot_openid":        bot.ID,
		"at_all_mode":          s.cfg.Behavior.AtAllMode,
		"at_user_mode":         s.cfg.Behavior.AtUserMode,
	}
}

func (s *Service) Mappings() any {
	return s.store.Snapshot()
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func invalidArgument(err error) *mirai.CommandError {
	return &mirai.CommandError{Code: 400, Message: "invalid command content: " + err.Error()}
}

func unknownTarget(kind string) *mirai.CommandError {
	return &mirai.CommandError{Code: 5, Message: kind + " target is unknown"}
}
