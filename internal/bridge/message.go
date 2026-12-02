package bridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"starbridge/internal/config"
	"starbridge/internal/mapping"
	"starbridge/internal/mirai"
	"starbridge/internal/qqapi"
)

type sendCommand struct {
	Target       int64             `json:"target"`
	MessageChain []json.RawMessage `json:"messageChain"`
	Quote        int64             `json:"quote"`
}

type messageElement struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Target  int64  `json:"target"`
	Display string `json:"display"`
	URL     string `json:"url"`
	Base64  string `json:"base64"`
	ImageID string `json:"imageId"`
}

type outboundPart struct {
	text string
	// markdown 为 true 表示该段文本使用了只有 markdown 消息才生效的标签
	// （例如 <qqbot-at-user id="" />），必须按 msg_type=2 发送。
	markdown bool
	image    *qqapi.MediaSource
}

func (s *Service) sendMessage(ctx context.Context, scene string, content json.RawMessage) (any, *mirai.CommandError) {
	var command sendCommand
	if err := json.Unmarshal(content, &command); err != nil {
		return nil, invalidArgument(err)
	}
	if command.Target <= 0 {
		return nil, &mirai.CommandError{Code: 400, Message: "target must be positive"}
	}

	var openID string
	var group mapping.Group
	if scene == "group" {
		var ok bool
		group, ok = s.store.GroupByLegacy(command.Target)
		if !ok || (!group.Configured && !s.cfg.Behavior.AcceptUnmappedGroups) {
			return nil, unknownTarget("group")
		}
		openID = group.OpenID
	} else {
		user, ok := s.store.UserByLegacy(command.Target)
		if !ok {
			return nil, unknownTarget("user")
		}
		openID = user.OpenID
	}

	parts, commandErr := s.translateChain(scene, group, command.MessageChain)
	if commandErr != nil {
		return nil, commandErr
	}
	if len(parts) == 0 {
		return nil, &mirai.CommandError{Code: 400, Message: "messageChain contains no sendable elements"}
	}

	var localMessageID int64 = -1
	for _, part := range parts {
		request := qqapi.SendRequest{}
		if command.Quote != 0 {
			messageID, seq, ok := s.tracker.NextReply(command.Quote, scene, openID)
			if !ok {
				return nil, &mirai.CommandError{Code: 5, Message: "quoted message is unknown, expired, or belongs to another target"}
			}
			request.MsgID = messageID
			request.MsgSeq = seq
		} else if messageID, seq, ok := s.tracker.NextRecentReply(
			scene,
			openID,
			s.cfg.Behavior.PassiveReplyWindow,
		); ok {
			request.MsgID = messageID
			request.MsgSeq = seq
		}

		if part.image != nil {
			var fileInfo string
			var err error
			if scene == "group" {
				fileInfo, err = s.client.UploadGroupImage(ctx, openID, *part.image)
			} else {
				fileInfo, err = s.client.UploadUserImage(ctx, openID, *part.image)
			}
			if err != nil {
				s.log.Error("上传图片失败", "scene", scene, "target", command.Target, "error", err)
				return nil, mapQQError(err)
			}
			request.MsgType = qqapi.MsgTypeMedia
			request.Media = &qqapi.Media{FileInfo: fileInfo}
		} else if part.markdown {
			request.MsgType = qqapi.MsgTypeMarkdown
			request.Markdown = &qqapi.Markdown{Content: part.text}
		} else {
			request.MsgType = qqapi.MsgTypeText
			request.Content = part.text
		}

		summary := preview(part.text, 40)
		if part.image != nil {
			summary = "[图片]"
		}
		s.log.Info("发送消息",
			"scene", scene,
			"target", command.Target,
			"msg_type", request.MsgType,
			"passive", request.MsgID != "",
			"msg_seq", request.MsgSeq,
			"content", summary,
		)

		var response qqapi.SendResponse
		var err error
		if scene == "group" {
			response, err = s.client.SendGroup(ctx, openID, request)
		} else {
			response, err = s.client.SendUser(ctx, openID, request)
		}
		if err != nil {
			s.log.Error("发送消息失败", "scene", scene, "target", command.Target, "msg_type", request.MsgType, "error", err)
			return nil, mapQQError(err)
		}
		s.log.Info("发送成功", "scene", scene, "target", command.Target, "message_id", response.ID)
		localMessageID = s.tracker.Track(response.ID, scene, openID)
	}
	return map[string]any{"messageId": localMessageID}, nil
}

func (s *Service) translateChain(scene string, group mapping.Group, chain []json.RawMessage) ([]outboundPart, *mirai.CommandError) {
	var parts []outboundPart
	var text strings.Builder
	markdownOnly := false
	flushText := func() {
		if text.Len() == 0 {
			return
		}
		parts = append(parts, outboundPart{text: text.String(), markdown: markdownOnly})
		text.Reset()
		markdownOnly = false
	}

	for _, raw := range chain {
		var element messageElement
		if err := json.Unmarshal(raw, &element); err != nil {
			return nil, invalidArgument(err)
		}
		switch element.Type {
		case "Plain":
			text.WriteString(element.Text)
		case "At":
			if scene != "group" {
				text.WriteString(firstNonEmpty(element.Display, fmt.Sprintf("@%d", element.Target)))
				continue
			}
			member, ok := s.store.MemberByLegacy(group.LegacyID, element.Target)
			if !ok {
				text.WriteString(fmt.Sprintf(s.cfg.Behavior.UnknownAtFormat, element.Target))
				continue
			}
			// 官方自 2026 年起推荐 <qqbot-at-user id="" />，并标记 <@openid> 即将弃用；
			// 但群聊里 @指定成员 只有 markdown 消息才渲染，所以是否切换由配置决定。
			if s.cfg.Behavior.AtUserMode == config.AtUserModeMarkdown {
				text.WriteString(`<qqbot-at-user id="`)
				text.WriteString(member.OpenID)
				text.WriteString(`" />`)
				markdownOnly = true
				continue
			}
			text.WriteString("<@" + member.OpenID + ">")
		case "AtAll":
			switch s.cfg.Behavior.AtAllMode {
			case config.AtAllModeOff:
				// 丢弃。
			case config.AtAllModeText:
				text.WriteString(s.cfg.Behavior.AtAllText)
			default:
				text.WriteString("<qqbot-at-everyone />")
			}
		case "Image", "FlashImage":
			flushText()
			source, err := s.imageSource(element)
			if err != nil {
				return nil, &mirai.CommandError{Code: 6, Message: err.Error()}
			}
			parts = append(parts, outboundPart{image: &source})
		case "Source", "Quote":
			// Metadata is not part of an outgoing QQ message.
		default:
			if element.Type != "" {
				text.WriteString("[不支持的消息元素: " + element.Type + "]")
			}
		}
	}
	flushText()
	return parts, nil
}

func (s *Service) imageSource(element messageElement) (qqapi.MediaSource, error) {
	if element.URL != "" {
		return qqapi.MediaSource{URL: element.URL}, nil
	}
	if element.Base64 != "" {
		encoded := element.Base64
		if comma := strings.IndexByte(encoded, ','); strings.HasPrefix(encoded, "data:") && comma >= 0 {
			encoded = encoded[comma+1:]
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			data, err = base64.RawStdEncoding.DecodeString(encoded)
		}
		if err != nil {
			return qqapi.MediaSource{}, fmt.Errorf("decode image base64: %w", err)
		}
		return qqapi.MediaSource{Data: data}, nil
	}
	if element.ImageID != "" {
		if source, ok := s.stagedImage(element.ImageID); ok {
			return source, nil
		}
	}
	return qqapi.MediaSource{}, errors.New("image has no url, base64, or valid staged imageId")
}

func mapQQError(err error) *mirai.CommandError {
	var apiErr *qqapi.APIError
	if !errors.As(err, &apiErr) {
		return &mirai.CommandError{Code: 500, Message: err.Error()}
	}
	message := apiErr.Error()
	switch {
	case apiErr.StatusCode == http.StatusNotFound:
		return &mirai.CommandError{Code: 5, Message: message}
	case apiErr.StatusCode == http.StatusForbidden:
		return &mirai.CommandError{Code: 20, Message: message}
	case strings.Contains(strings.ToLower(apiErr.Message), "length"), strings.Contains(apiErr.Message, "过长"):
		return &mirai.CommandError{Code: 30, Message: message}
	case apiErr.StatusCode == http.StatusBadRequest:
		return &mirai.CommandError{Code: 400, Message: message}
	default:
		return &mirai.CommandError{Code: 500, Message: message}
	}
}
