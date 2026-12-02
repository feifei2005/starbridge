package qqapi

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

type APIError struct {
	StatusCode int
	Code       int64
	Message    string
	TraceID    string
	Body       string
}

func (e *APIError) Error() string {
	detail := e.Message
	if detail == "" {
		detail = e.Body
	}
	if detail == "" {
		detail = "unknown QQ API error"
	}
	if e.TraceID != "" {
		return fmt.Sprintf("qq api error (http=%d code=%d trace=%s): %s", e.StatusCode, e.Code, e.TraceID, detail)
	}
	return fmt.Sprintf("qq api error (http=%d code=%d): %s", e.StatusCode, e.Code, detail)
}

type GatewayInfo struct {
	URL string `json:"url"`
}

type BotUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Bot      bool   `json:"bot"`
}

type Media struct {
	FileInfo string `json:"file_info"`
}

// Markdown 对应官方 msg_type=2 的 markdown 内容体。
// 群聊中 @指定成员（<qqbot-at-user id="" />）只在 markdown 消息里生效。
type Markdown struct {
	Content          string `json:"content"`
	ForceVerifyImage *bool  `json:"force_verify_image_resource,omitempty"`
}

// 官方发送消息的 msg_type 取值。
const (
	MsgTypeText     = 0
	MsgTypeMarkdown = 2
	MsgTypeMedia    = 7
)

type SendRequest struct {
	MsgType  int       `json:"msg_type"`
	Content  string    `json:"content,omitempty"`
	Markdown *Markdown `json:"markdown,omitempty"`
	Media    *Media    `json:"media,omitempty"`
	MsgID    string    `json:"msg_id,omitempty"`
	EventID  string    `json:"event_id,omitempty"`
	MsgSeq   int       `json:"msg_seq,omitempty"`
}

type SendResponse struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
}

type FileResponse struct {
	FileUUID string `json:"file_uuid"`
	FileInfo string `json:"file_info"`
	TTL      int    `json:"ttl"`
}

type UploadPart struct {
	Index        int       `json:"index"`
	PresignedURL string    `json:"presigned_url"`
	BlockSize    flexInt64 `json:"block_size"`
}

type UploadConfig struct {
	Concurrency  int `json:"concurrency"`
	RetryTimeout int `json:"retry_timeout"`
	RetryDelay   int `json:"retry_delay"`
}

type UploadPrepareResponse struct {
	UploadID     string       `json:"upload_id"`
	BlockSize    flexInt64    `json:"block_size"`
	Parts        []UploadPart `json:"parts"`
	UploadConfig UploadConfig `json:"upload_config"`
}

type flexInt64 int64

func (i *flexInt64) UnmarshalJSON(data []byte) error {
	var number int64
	if len(data) > 0 && data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return err
		}
		number = parsed
	} else if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*i = flexInt64(number)
	return nil
}

type GatewayPayload struct {
	ID string          `json:"id,omitempty"`
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

type MessageEvent struct {
	ID          string       `json:"id"`
	Author      EventAuthor  `json:"author"`
	Content     string       `json:"content"`
	GroupOpenID string       `json:"group_openid"`
	GroupID     string       `json:"group_id"`
	Timestamp   string       `json:"timestamp"`
	MessageType int          `json:"message_type"`
	Mentions    []Mention    `json:"mentions"`
	Attachments []Attachment `json:"attachments"`
}

type EventAuthor struct {
	ID           string `json:"id"`
	Username     string `json:"username"`
	Bot          bool   `json:"bot"`
	UnionOpenID  string `json:"union_openid"`
	UserOpenID   string `json:"user_openid"`
	MemberOpenID string `json:"member_openid"`
	MemberRole   string `json:"member_role"`
}

type Attachment struct {
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Size        int64  `json:"size"`
}

type Mention struct {
	Scope        string `json:"scope"`
	Bot          bool   `json:"bot"`
	ID           string `json:"id"`
	IsYou        bool   `json:"is_you"`
	MemberOpenID string `json:"member_openid"`
	Username     string `json:"username"`
}

// SetMemberMuteState 对应 POST /v2/groups/{group_openid}/restrict_chat_setting 的 members 项。
type SetMemberMuteState struct {
	Op           string `json:"op"` // add 增加 / update 改到期时间 / del 解除
	MemberOpenID string `json:"member_openid"`
	MuteExpireAt string `json:"mute_expire_at,omitempty"` // RFC3339；op=del 时传空串立即解除
}

// GroupBotState 对应 GET /v2/groups/{group_openid}/bot_state。
// MemberRole 是**机器人自己**在该群的身份（member/admin/owner），
// 可以用来判断能否 @全体成员，不必再靠人工声明。
type GroupBotState struct {
	MemberOpenID      string `json:"member_openid"`
	JoinedAt          string `json:"joined_at"`
	AllowProactiveMsg bool   `json:"allow_proactive_msg"`
	RecvMsgSetting    string `json:"recv_msg_setting"`
	MemberRole        string `json:"member_role"`
}

type ReadyEvent struct {
	SessionID string  `json:"session_id"`
	User      BotUser `json:"user"`
}

// GroupRobotEvent 对应 GROUP_ADD_ROBOT / GROUP_DEL_ROBOT 事件体。
type GroupRobotEvent struct {
	GroupOpenID    string `json:"group_openid"`
	OpMemberOpenID string `json:"op_member_openid"`
	Timestamp      int64  `json:"timestamp"`
}

// GroupPushStateEvent 对应 GROUP_MSG_RECEIVE / GROUP_MSG_REJECT 事件体，
// 表示群管理员在机器人资料页开启/关闭了主动消息推送。
type GroupPushStateEvent struct {
	GroupOpenID    string `json:"group_openid"`
	OpMemberOpenID string `json:"op_member_openid"`
	Timestamp      int64  `json:"timestamp"`
}

// C2CPushStateEvent 对应 C2C_MSG_RECEIVE / C2C_MSG_REJECT 事件体。
type C2CPushStateEvent struct {
	OpenID    string `json:"openid"`
	Timestamp int64  `json:"timestamp"`
}
