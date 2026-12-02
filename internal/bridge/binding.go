package bridge

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"starbridge/internal/mapping"
	"starbridge/internal/qqapi"
)

type bindingCommand int

const (
	bindingCommandNone bindingCommand = iota
	bindingCommandGroup
	bindingCommandUser
	bindingCommandGroupRebind
	bindingCommandUserRebind
	bindingCommandGrantAdmin
	bindingCommandRevokeAdmin
	bindingCommandListAdmin
	bindingCommandRequestUserRebind
	bindingCommandApproveUserRebind
	bindingCommandUserUnbind
	bindingCommandSetBotPermission
)

type pendingRebind struct {
	groupOpenID  string
	memberOpenID string
	newLegacyID  int64
	expiresAt    time.Time
}

func (s *Service) handleGroupBindingCommand(ctx context.Context, event qqapi.MessageEvent, group mapping.Group, member mapping.Member) (bool, error) {
	kind, legacyID, parseErr := s.parseBindingCommand(event.Content)
	if kind == bindingCommandNone {
		return false, nil
	}
	if parseErr != nil {
		return true, s.replyGroupBinding(ctx, event, "绑定格式错误："+parseErr.Error())
	}
	globalAdmin := s.isGlobalAdmin(member.LegacyID)
	temporaryAdmin := s.isTemporaryGroupAdmin(member)

	switch kind {
	case bindingCommandGroup, bindingCommandGroupRebind:
		if !globalAdmin && !temporaryAdmin {
			return true, s.replyGroupBinding(ctx, event, "操作失败：仅管理员可以绑定群号")
		}
		var bound mapping.Group
		var err error
		if group.Configured && group.LegacyID == legacyID {
			if kind == bindingCommandGroup {
				return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("当前群已经绑定：%d，无需重复操作", legacyID))
			}
			return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("群号没有变化：%d，无需重复换绑", legacyID))
		}
		if kind == bindingCommandGroupRebind {
			bound, err = s.store.RebindGroup(group.OpenID, legacyID)
		} else {
			bound, err = s.store.BindGroup(group.OpenID, legacyID)
		}
		if err != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
		}
		s.log.Info("群映射已建立",
			"action", bindingActionName(kind),
			"group_openid", group.OpenID,
			"legacy_id", bound.LegacyID,
			"operator_openid", member.OpenID,
			"operator_legacy_id", member.LegacyID,
			"operator_name", event.Author.Username,
		)
		return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("%s成功：%d", bindingActionName(kind), bound.LegacyID))
	case bindingCommandUser:
		if member.Configured && member.LegacyID == legacyID {
			return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("你已经绑定QQ：%d，无需重复操作", legacyID))
		}
		bound, err := s.store.BindMember(group.OpenID, member.OpenID, legacyID)
		if err != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
		}
		s.log.Info("成员映射已建立",
			"group_legacy_id", group.LegacyID,
			"member_openid", member.OpenID,
			"legacy_id", bound.LegacyID,
			"member_name", event.Author.Username,
		)
		promoted, err := s.store.EnsureFirstAdministrator(bound.LegacyID)
		if err != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
		}
		message := fmt.Sprintf("绑定QQ成功：%d", bound.LegacyID)
		if promoted {
			message += "；你已成为首位全局管理员"
		}
		return true, s.replyGroupBinding(ctx, event, message)
	case bindingCommandUserRebind:
		target := member.OpenID
		if !globalAdmin && !temporaryAdmin {
			return true, s.replyGroupBinding(ctx, event, "操作失败：换绑仅限管理员或本群临时管理员")
		}
		if member.Configured && member.LegacyID == legacyID {
			return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("QQ号没有变化：%d，无需重复换绑", legacyID))
		}
		bound, err := s.store.RebindMember(group.OpenID, target, legacyID)
		if err != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
		}
		return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("换绑QQ成功：%d", bound.LegacyID))
	case bindingCommandUserUnbind:
		if !globalAdmin && !temporaryAdmin {
			return true, s.replyGroupBinding(ctx, event, "操作失败：仅管理员可以解绑用户")
		}
		target := s.rebindMention(event)
		if target == "" {
			return true, s.replyGroupBinding(ctx, event, "操作失败：请使用 /解绑QQ @目标用户")
		}
		for _, mention := range event.Mentions {
			mentionedID := firstNonEmpty(mention.MemberOpenID, mention.ID)
			if mentionedID == target {
				if _, err := s.store.ObserveMember(group.OpenID, target, "", mention.Username, "member"); err != nil {
					return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
				}
				break
			}
		}
		oldLegacyID, err := s.store.UnbindMember(group.OpenID, target)
		if err != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
		}
		return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("解绑QQ成功：%d；该用户现在可以重新绑定", oldLegacyID))
	case bindingCommandRequestUserRebind:
		if !member.Bound {
			return true, s.replyGroupBinding(ctx, event, "操作失败：请先绑定自己的 QQ 号")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if existing, ok := s.pendingRebinds[group.OpenID]; ok && time.Now().Before(existing.expiresAt) {
			return true, s.replyGroupBinding(ctx, event, "操作失败：本群已有待审核换绑申请")
		}
		s.pendingRebinds[group.OpenID] = pendingRebind{group.OpenID, member.OpenID, legacyID, time.Now().Add(5 * time.Minute)}
		return true, s.replyGroupBinding(ctx, event, "换绑申请已提交，5分钟内等待管理员使用 /通过换绑QQ")
	case bindingCommandApproveUserRebind:
		if !globalAdmin && !temporaryAdmin {
			return true, s.replyGroupBinding(ctx, event, "操作失败：仅管理员可以审核换绑")
		}
		s.mu.Lock()
		pending, ok := s.pendingRebinds[group.OpenID]
		if ok {
			delete(s.pendingRebinds, group.OpenID)
		}
		s.mu.Unlock()
		if !ok || time.Now().After(pending.expiresAt) {
			return true, s.replyGroupBinding(ctx, event, "操作失败：没有有效的换绑申请")
		}
		bound, err := s.store.RebindMember(group.OpenID, pending.memberOpenID, pending.newLegacyID)
		if err != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
		}
		return true, s.replyGroupBinding(ctx, event, fmt.Sprintf("换绑申请已通过：%d", bound.LegacyID))
	case bindingCommandGrantAdmin, bindingCommandRevokeAdmin, bindingCommandListAdmin:
		if !globalAdmin {
			return true, s.replyGroupBinding(ctx, event, "操作失败：仅全局管理员可以管理管理员名单")
		}
		return true, s.handleAdministratorCommand(ctx, event, kind, legacyID)
	case bindingCommandSetBotPermission:
		if !globalAdmin && !temporaryAdmin {
			return true, s.replyGroupBinding(ctx, event, "操作失败：仅管理员可以设置机器人在本群的身份")
		}
		permission, perr := permissionFromText(event.Content)
		if perr != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+perr.Error())
		}
		updated, err := s.store.SetBotPermission(group.OpenID, permission)
		if err != nil {
			return true, s.replyGroupBinding(ctx, event, "操作失败："+err.Error())
		}
		return true, s.replyGroupBinding(ctx, event,
			fmt.Sprintf("机器人本群身份已设为：%s；StarBot 会据此判断能否 @全体成员（StarBridge 每 10 分钟会用官方 bot_state 校正，以 QQ 实际身份为准）", s.botPermission(updated)))
	}
	return false, nil
}

func (s *Service) handleUserBindingCommand(ctx context.Context, event qqapi.MessageEvent, user mapping.User) (bool, error) {
	kind, legacyID, parseErr := s.parseBindingCommand(event.Content)
	if kind == bindingCommandNone {
		return false, nil
	}
	if kind == bindingCommandGroup || kind == bindingCommandGroupRebind || kind == bindingCommandRequestUserRebind || kind == bindingCommandApproveUserRebind || kind == bindingCommandUserUnbind || kind == bindingCommandSetBotPermission {
		return true, s.replyUserBinding(ctx, event, "绑定失败：该命令只能在群内使用")
	}
	if parseErr != nil {
		return true, s.replyUserBinding(ctx, event, "绑定格式错误："+parseErr.Error())
	}
	globalAdmin := s.isGlobalAdmin(user.LegacyID)
	if kind == bindingCommandGrantAdmin || kind == bindingCommandRevokeAdmin || kind == bindingCommandListAdmin {
		if !globalAdmin {
			return true, s.replyUserBinding(ctx, event, "操作失败：仅全局管理员可以管理管理员名单")
		}
		return true, s.handleAdministratorCommand(ctx, event, kind, legacyID)
	}
	if kind == bindingCommandUserRebind && !globalAdmin {
		return true, s.replyUserBinding(ctx, event, "操作失败：私聊换绑仅限全局管理员")
	}
	if user.Configured && user.LegacyID == legacyID {
		if kind == bindingCommandUser {
			return true, s.replyUserBinding(ctx, event, fmt.Sprintf("你已经绑定QQ：%d，无需重复操作", legacyID))
		}
		return true, s.replyUserBinding(ctx, event, fmt.Sprintf("QQ号没有变化：%d，无需重复换绑", legacyID))
	}
	var bound mapping.User
	var err error
	if kind == bindingCommandUserRebind {
		bound, err = s.store.RebindUser(user.OpenID, legacyID)
	} else {
		bound, err = s.store.BindUser(user.OpenID, legacyID)
	}
	if err != nil {
		return true, s.replyUserBinding(ctx, event, "操作失败："+err.Error())
	}
	promoted := false
	if kind == bindingCommandUser {
		promoted, err = s.store.EnsureFirstAdministrator(bound.LegacyID)
		if err != nil {
			return true, s.replyUserBinding(ctx, event, "操作失败："+err.Error())
		}
	}
	message := fmt.Sprintf("%s成功：%d", bindingActionName(kind), bound.LegacyID)
	if promoted {
		message += "；你已成为首位全局管理员"
	}
	return true, s.replyUserBinding(ctx, event, message)
}

func (s *Service) parseBindingCommand(content string) (bindingCommand, int64, error) {
	if !s.cfg.Bindings.Enabled {
		return bindingCommandNone, 0, nil
	}
	fields := strings.Fields(bindingPlainText(content))
	if len(fields) == 0 {
		return bindingCommandNone, 0, nil
	}
	command := fields[0]
	prefix := s.cfg.Bindings.CommandPrefix
	if prefix != "/" {
		command = strings.TrimPrefix(command, "/")
	}
	kind := bindingCommandNone
	switch {
	case command == prefix+s.cfg.Bindings.GroupCommand:
		kind = bindingCommandGroup
	case strings.EqualFold(command, prefix+s.cfg.Bindings.UserCommand):
		kind = bindingCommandUser
	case command == prefix+s.cfg.Bindings.GroupRebindCommand:
		kind = bindingCommandGroupRebind
	case strings.EqualFold(command, prefix+s.cfg.Bindings.UserRebindCommand):
		kind = bindingCommandUserRebind
	case strings.EqualFold(command, prefix+s.cfg.Bindings.UserUnbindCommand):
		kind = bindingCommandUserUnbind
	case command == prefix+s.cfg.Bindings.GrantAdminCommand:
		kind = bindingCommandGrantAdmin
	case command == prefix+s.cfg.Bindings.RevokeAdminCommand:
		kind = bindingCommandRevokeAdmin
	case command == prefix+s.cfg.Bindings.ListAdminCommand:
		kind = bindingCommandListAdmin
	case command == prefix+"申请换绑QQ":
		kind = bindingCommandRequestUserRebind
	case command == prefix+"通过换绑QQ":
		kind = bindingCommandApproveUserRebind
	case command == prefix+s.cfg.Bindings.BotPermissionCommand:
		kind = bindingCommandSetBotPermission
	default:
		return bindingCommandNone, 0, nil
	}
	if kind == bindingCommandListAdmin || kind == bindingCommandApproveUserRebind || kind == bindingCommandUserUnbind {
		if len(fields) != 1 {
			return kind, 0, fmt.Errorf("请使用“%s”", command)
		}
		return kind, 0, nil
	}
	if kind == bindingCommandSetBotPermission {
		if len(fields) != 2 {
			return kind, 0, fmt.Errorf("请使用“%s 管理员|群主|成员”", command)
		}
		return kind, 0, nil
	}
	if len(fields) != 2 {
		return kind, 0, fmt.Errorf("请使用“%s <号码>”", command)
	}
	legacyID, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || legacyID <= 0 {
		return kind, 0, fmt.Errorf("号码必须是正整数")
	}
	return kind, legacyID, nil
}

func (s *Service) rebindMention(event qqapi.MessageEvent) string {
	bot, _ := s.botProvider()
	for _, mention := range event.Mentions {
		if mention.Bot || mention.IsYou || mention.ID == bot.ID {
			continue
		}
		if mention.MemberOpenID != "" {
			return mention.MemberOpenID
		}
		if mention.ID != "" {
			return mention.ID
		}
	}
	return ""
}

func (s *Service) handleAdministratorCommand(ctx context.Context, event qqapi.MessageEvent, kind bindingCommand, legacyID int64) error {
	var content string
	var err error
	switch kind {
	case bindingCommandGrantAdmin:
		if s.store.IsAdministrator(legacyID) {
			content = fmt.Sprintf("该QQ已经是全局管理员：%d，无需重复操作", legacyID)
			break
		}
		err = s.store.GrantAdministrator(legacyID)
		content = fmt.Sprintf("设为管理员成功：%d", legacyID)
	case bindingCommandRevokeAdmin:
		err = s.store.RevokeAdministrator(legacyID)
		content = fmt.Sprintf("取消管理员成功：%d", legacyID)
	case bindingCommandListAdmin:
		ids := make([]string, 0)
		for _, admin := range s.store.Administrators() {
			ids = append(ids, strconv.FormatInt(admin.LegacyID, 10))
		}
		content = "全局管理员：" + strings.Join(ids, "、")
	}
	if err != nil {
		content = "操作失败：" + err.Error()
	}
	if event.GroupOpenID != "" {
		return s.replyGroupBinding(ctx, event, content)
	}
	return s.replyUserBinding(ctx, event, content)
}

func bindingActionName(command bindingCommand) string {
	switch command {
	case bindingCommandGroup:
		return "绑定群"
	case bindingCommandUser:
		return "绑定QQ"
	case bindingCommandGroupRebind:
		return "换绑群"
	case bindingCommandUserRebind:
		return "换绑QQ"
	default:
		return "绑定"
	}
}

func (s *Service) isGlobalAdmin(legacyID int64) bool {
	return legacyID > 0 && s.store.IsAdministrator(legacyID)
}
func (s *Service) isTemporaryGroupAdmin(member mapping.Member) bool {
	return member.Permission == "OWNER" || member.Permission == "ADMINISTRATOR"
}

func bindingPlainText(content string) string {
	var plain strings.Builder
	for _, token := range splitMentions(content) {
		if token.openID == "" {
			plain.WriteString(token.text)
		}
	}
	return strings.TrimSpace(plain.String())
}

// permissionFromText 从 "/设置机器人权限 管理员" 这类命令里取出权限关键字。
func permissionFromText(content string) (string, error) {
	fields := strings.Fields(bindingPlainText(content))
	if len(fields) != 2 {
		return "", fmt.Errorf("请使用“/设置机器人权限 管理员|群主|成员”")
	}
	switch strings.TrimSpace(fields[1]) {
	case "成员", "普通成员", "MEMBER", "member":
		return "MEMBER", nil
	case "管理员", "管理", "ADMIN", "ADMINISTRATOR", "admin":
		return "ADMINISTRATOR", nil
	case "群主", "OWNER", "owner":
		return "OWNER", nil
	default:
		return "", fmt.Errorf("身份只能是管理员、群主或成员")
	}
}

func (s *Service) replyGroupBinding(ctx context.Context, event qqapi.MessageEvent, content string) error {
	_, err := s.client.SendGroup(ctx, event.GroupOpenID, qqapi.SendRequest{MsgType: 0, Content: content, MsgID: event.ID, MsgSeq: 1})
	return err
}

func (s *Service) replyUserBinding(ctx context.Context, event qqapi.MessageEvent, content string) error {
	userOpenID := firstNonEmpty(event.Author.UserOpenID, event.Author.ID)
	_, err := s.client.SendUser(ctx, userOpenID, qqapi.SendRequest{MsgType: 0, Content: content, MsgID: event.ID, MsgSeq: 1})
	return err
}
