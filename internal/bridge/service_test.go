package bridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"starbridge/internal/config"
	"starbridge/internal/mapping"
	"starbridge/internal/qqapi"
)

type fakeQQClient struct {
	mu           sync.Mutex
	groupSends   []qqapi.SendRequest
	userSends    []qqapi.SendRequest
	groupUploads []qqapi.MediaSource
	userUploads  []qqapi.MediaSource
	mutes        []muteCall
	botStates    map[string]qqapi.GroupBotState
	stateCalls   []string
}

func (f *fakeQQClient) SendGroup(_ context.Context, _ string, request qqapi.SendRequest) (qqapi.SendResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupSends = append(f.groupSends, request)
	return qqapi.SendResponse{ID: "group-response"}, nil
}

func (f *fakeQQClient) SendUser(_ context.Context, _ string, request qqapi.SendRequest) (qqapi.SendResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userSends = append(f.userSends, request)
	return qqapi.SendResponse{ID: "user-response"}, nil
}

func (f *fakeQQClient) UploadGroupImage(_ context.Context, _ string, source qqapi.MediaSource) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupUploads = append(f.groupUploads, source)
	return "group-file-info", nil
}

func (f *fakeQQClient) UploadUserImage(_ context.Context, _ string, source qqapi.MediaSource) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userUploads = append(f.userUploads, source)
	return "user-file-info", nil
}

func (f *fakeQQClient) SetMemberMute(_ context.Context, groupOpenID string, members []qqapi.SetMemberMuteState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mutes = append(f.mutes, muteCall{groupOpenID: groupOpenID, members: members})
	return nil
}

type muteCall struct {
	groupOpenID string
	members     []qqapi.SetMemberMuteState
}

func (f *fakeQQClient) GroupBotState(_ context.Context, groupOpenID string) (qqapi.GroupBotState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stateCalls = append(f.stateCalls, groupOpenID)
	state, ok := f.botStates[groupOpenID]
	if !ok {
		return qqapi.GroupBotState{}, errors.New("bot_state unavailable")
	}
	return state, nil
}

func testConfig() config.Config {
	return config.Config{
		Mirai: config.MiraiConfig{Account: 900001, VerifyKey: "key"},
		Behavior: config.BehaviorConfig{
			AcceptUnmappedGroups: true,
			AtAllMode:            config.AtAllModeTag,
			AtAllText:            "@全体成员（不支持）",
			AtUserMode:           config.AtUserModeLegacy,
			BotPermission:        "MEMBER",
			UnknownAtFormat:      "@%d",
			PassiveReplyWindow:   30 * time.Second,
		},
	}
}

func newTestService(t *testing.T, cfg config.Config, groups []config.GroupMapping, users []config.UserMapping) (*Service, *fakeQQClient) {
	t.Helper()
	store, err := mapping.New(filepath.Join(t.TempDir(), "mappings.json"), groups, users)
	if err != nil {
		t.Fatal(err)
	}
	client := new(fakeQQClient)
	service, err := NewService(
		cfg,
		store,
		client,
		func() (qqapi.BotUser, bool) { return qqapi.BotUser{ID: "bot-openid", Username: "机器人"}, true },
		func() bool { return true },
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	return service, client
}

func TestUnionOpenIDProducesSameAriadneUserIDAcrossGroupAndC2C(t *testing.T) {
	service, _ := newTestService(t, testConfig(), nil, nil)
	var events []map[string]any
	service.SetPublisher(func(event any) {
		data, _ := json.Marshal(event)
		var decoded map[string]any
		_ = json.Unmarshal(data, &decoded)
		events = append(events, decoded)
	})

	groupData, _ := json.Marshal(qqapi.MessageEvent{
		ID:          "group-message",
		GroupOpenID: "group-openid",
		Content:     " /绑定 123",
		Timestamp:   "2026-08-05T12:00:00+08:00",
		Author: qqapi.EventAuthor{
			MemberOpenID: "member-openid",
			UnionOpenID:  "union-openid",
			Username:     "测试用户",
			MemberRole:   "member",
		},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{
		ID: "dispatch-group", T: "GROUP_AT_MESSAGE_CREATE", D: groupData,
	}); err != nil {
		t.Fatal(err)
	}
	friendData, _ := json.Marshal(qqapi.MessageEvent{
		ID:        "friend-message",
		Content:   "/确认绑定",
		Timestamp: "2026-08-05T12:00:01+08:00",
		Author: qqapi.EventAuthor{
			UserOpenID:  "user-openid",
			UnionOpenID: "union-openid",
			Username:    "测试用户",
		},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{
		ID: "dispatch-friend", T: "C2C_MESSAGE_CREATE", D: friendData,
	}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("expected two events, got %d", len(events))
	}
	groupSender := events[0]["sender"].(map[string]any)
	friendSender := events[1]["sender"].(map[string]any)
	if groupSender["id"] != friendSender["id"] {
		t.Fatalf("binding identity differs across scenes: group=%v friend=%v", groupSender["id"], friendSender["id"])
	}
	chain := events[0]["messageChain"].([]any)
	if chain[1].(map[string]any)["type"] != "At" || chain[2].(map[string]any)["text"] != "/绑定 123" {
		t.Fatalf("unexpected group message chain: %#v", chain)
	}
}

func TestConfiguredOldQQNumberFlowsIntoGroupAndFriendEvents(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	const oldQQ = int64(1000012345)
	groups := []config.GroupMapping{{
		LegacyID: 123456789,
		OpenID:   "group-openid",
		Members: []config.MemberMapping{{
			LegacyID:    oldQQ,
			OpenID:      "member-openid",
			UnionOpenID: "union-openid",
		}},
	}}
	users := []config.UserMapping{{
		LegacyID:    oldQQ,
		OpenID:      "user-openid",
		UnionOpenID: "union-openid",
	}}
	service, _ := newTestService(t, cfg, groups, users)
	var senderIDs []int64
	service.SetPublisher(func(event any) {
		data, _ := json.Marshal(event)
		var decoded struct {
			Sender struct {
				ID int64 `json:"id"`
			} `json:"sender"`
		}
		_ = json.Unmarshal(data, &decoded)
		senderIDs = append(senderIDs, decoded.Sender.ID)
	})

	groupData, _ := json.Marshal(qqapi.MessageEvent{
		ID: "group-message", GroupOpenID: "group-openid", Content: "/绑定 123",
		Author: qqapi.EventAuthor{MemberOpenID: "member-openid", UnionOpenID: "union-openid"},
	})
	friendData, _ := json.Marshal(qqapi.MessageEvent{
		ID: "friend-message", Content: "/确认绑定",
		Author: qqapi.EventAuthor{UserOpenID: "user-openid", UnionOpenID: "union-openid"},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{ID: "dispatch-1", T: "GROUP_AT_MESSAGE_CREATE", D: groupData}); err != nil {
		t.Fatal(err)
	}
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{ID: "dispatch-2", T: "C2C_MESSAGE_CREATE", D: friendData}); err != nil {
		t.Fatal(err)
	}
	if len(senderIDs) != 2 || senderIDs[0] != oldQQ || senderIDs[1] != oldQQ {
		t.Fatalf("old QQ number was not preserved in events: %#v", senderIDs)
	}
}

func TestBindingCommandsPersistRealGroupAndQQNumbers(t *testing.T) {
	cfg := testConfig()
	cfg.Bindings = config.BindingsConfig{
		Enabled:            true,
		GroupAdminOnly:     false,
		CommandPrefix:      "#",
		GroupCommand:       "绑定群",
		UserCommand:        "绑定QQ",
		GroupRebindCommand: "换绑群",
		UserRebindCommand:  "换绑QQ",
	}
	service, client := newTestService(t, cfg, nil, nil)
	published := 0
	service.SetPublisher(func(any) { published++ })

	groupBinding, _ := json.Marshal(qqapi.MessageEvent{
		ID: "bind-group-message", GroupOpenID: "group-openid", Content: "<@bot-openid> #绑定群 123456789",
		Author: qqapi.EventAuthor{MemberOpenID: "member-openid", Username: "群成员", MemberRole: "OWNER"},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{
		ID: "bind-group-dispatch", T: "GROUP_AT_MESSAGE_CREATE", D: groupBinding,
	}); err != nil {
		t.Fatal(err)
	}
	userBinding, _ := json.Marshal(qqapi.MessageEvent{
		ID: "bind-user-message", GroupOpenID: "group-openid", Content: "#绑定QQ 99887766",
		Author: qqapi.EventAuthor{MemberOpenID: "member-openid", Username: "群成员", MemberRole: "OWNER"},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{
		ID: "bind-user-dispatch", T: "GROUP_AT_MESSAGE_CREATE", D: userBinding,
	}); err != nil {
		t.Fatal(err)
	}
	groupRebinding, _ := json.Marshal(qqapi.MessageEvent{
		ID: "rebind-group-message", GroupOpenID: "group-openid", Content: "#换绑群 123456790",
		Author: qqapi.EventAuthor{MemberOpenID: "member-openid", Username: "群成员", MemberRole: "OWNER"},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{
		ID: "rebind-group-dispatch", T: "GROUP_AT_MESSAGE_CREATE", D: groupRebinding,
	}); err != nil {
		t.Fatal(err)
	}
	userRebinding, _ := json.Marshal(qqapi.MessageEvent{
		ID: "rebind-user-message", GroupOpenID: "group-openid", Content: "#换绑QQ 99887767",
		Author: qqapi.EventAuthor{MemberOpenID: "member-openid", Username: "群成员", MemberRole: "OWNER"},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{
		ID: "rebind-user-dispatch", T: "GROUP_AT_MESSAGE_CREATE", D: userRebinding,
	}); err != nil {
		t.Fatal(err)
	}

	group, ok := service.store.GroupByLegacy(123456790)
	if !ok || group.OpenID != "group-openid" || !group.Bound {
		t.Fatalf("group command did not persist mapping: %#v", group)
	}
	member, ok := service.store.MemberByLegacy(123456790, 99887767)
	if !ok || member.OpenID != "member-openid" || !member.Bound {
		t.Fatalf("user command did not persist member mapping: %#v", member)
	}
	if published != 0 {
		t.Fatalf("binding commands leaked into StarBot: %d events", published)
	}
	if len(client.groupSends) != 4 || client.groupSends[0].MsgID != "bind-group-message" ||
		client.groupSends[1].MsgID != "bind-user-message" ||
		client.groupSends[2].MsgID != "rebind-group-message" ||
		client.groupSends[3].MsgID != "rebind-user-message" {
		t.Fatalf("binding acknowledgements were not passive replies: %#v", client.groupSends)
	}
}

func TestFirstBindingBootstrapsAdministrator(t *testing.T) {
	cfg := testConfig()
	cfg.Bindings = config.BindingsConfig{
		Enabled:       true,
		CommandPrefix: "#",
		GroupCommand:  "绑定群",
		UserCommand:   "绑定QQ",
	}
	service, client := newTestService(t, cfg, nil, nil)
	data, _ := json.Marshal(qqapi.MessageEvent{
		ID: "protected-message", Content: "#绑定QQ 1142595583",
		Author: qqapi.EventAuthor{UserOpenID: "user-openid"},
	})
	if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{
		ID: "protected-dispatch", T: "C2C_MESSAGE_CREATE", D: data,
	}); err != nil {
		t.Fatal(err)
	}
	if len(client.userSends) != 1 || !strings.Contains(client.userSends[0].Content, "首位全局管理员") {
		t.Fatalf("first binding did not bootstrap administrator: %#v", client.userSends)
	}
	if !service.store.IsAdministrator(1142595583) {
		t.Fatal("first bound user was not persisted as administrator")
	}
}

func TestSlashCommandsAdministratorRolesUnbindAndApproval(t *testing.T) {
	cfg := testConfig()
	cfg.Bindings = config.BindingsConfig{
		Enabled: true, CommandPrefix: "/", GroupCommand: "绑定群", UserCommand: "绑定QQ",
		GroupRebindCommand: "换绑群", UserRebindCommand: "换绑QQ", UserUnbindCommand: "解绑QQ",
		GrantAdminCommand: "设为管理员", RevokeAdminCommand: "取消管理员", ListAdminCommand: "管理员列表",
	}
	service, client := newTestService(t, cfg, nil, nil)
	send := func(id, memberID, role, content string, mentions []qqapi.Mention) {
		t.Helper()
		data, _ := json.Marshal(qqapi.MessageEvent{
			ID: id, GroupOpenID: "group-openid", Content: content, Mentions: mentions,
			Author: qqapi.EventAuthor{MemberOpenID: memberID, Username: memberID, MemberRole: role},
		})
		if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{ID: "dispatch-" + id, T: "GROUP_MESSAGE_CREATE", D: data}); err != nil {
			t.Fatal(err)
		}
	}

	send("bind-admin", "member-a", "MEMBER", "/绑定QQ 10001", nil)
	if !service.store.IsAdministrator(10001) {
		t.Fatal("first bound user was not promoted")
	}
	send("repeat-bind", "member-a", "MEMBER", "/绑定QQ 10001", nil)
	if !strings.Contains(client.groupSends[1].Content, "无需重复操作") {
		t.Fatalf("repeated binding did not report unchanged state: %q", client.groupSends[1].Content)
	}
	send("bind-user", "member-b", "MEMBER", "/绑定QQ 10002", nil)
	send("grant", "member-a", "MEMBER", "/设为管理员 10002", nil)
	if !service.store.IsAdministrator(10002) {
		t.Fatal("administrator grant did not persist")
	}
	send("repeat-grant", "member-a", "MEMBER", "/设为管理员 10002", nil)
	if !strings.Contains(client.groupSends[4].Content, "已经是全局管理员") {
		t.Fatalf("repeated administrator grant did not report unchanged state: %q", client.groupSends[4].Content)
	}
	send("revoke", "member-a", "MEMBER", "/取消管理员 10002", nil)
	send("unbind", "member-a", "MEMBER", "/解绑QQ <@member-b>", []qqapi.Mention{{ID: "member-b", MemberOpenID: "member-b", Username: "B"}})
	if _, ok := service.store.MemberByOpenID("group-openid", "member-b"); ok {
		t.Fatal("administrator unbind did not delete member mapping")
	}

	send("rebind-user", "member-b", "MEMBER", "/绑定QQ 10003", nil)
	send("bind-group", "member-c", "OWNER", "/绑定群 20001", nil)
	send("role-revoked", "member-c", "MEMBER", "/换绑群 20002", nil)
	if _, ok := service.store.GroupByLegacy(20002); ok {
		t.Fatal("temporary administrator permission was not revoked")
	}

	send("request", "member-b", "MEMBER", "/申请换绑QQ 10004", nil)
	send("approve-denied", "member-c", "MEMBER", "/通过换绑QQ", nil)
	send("approve", "member-c", "OWNER", "/通过换绑QQ", nil)
	group, _ := service.store.GroupByOpenID("group-openid")
	member, ok := service.store.MemberByLegacy(group.LegacyID, 10004)
	if !ok || member.OpenID != "member-b" {
		t.Fatalf("approved rebind did not apply: %#v", member)
	}
	if len(client.groupSends) != 13 {
		t.Fatalf("unexpected acknowledgement count: %d", len(client.groupSends))
	}
}

func TestQQBindingDoesNotRequireAdministratorAuthorization(t *testing.T) {
	cfg := testConfig()
	cfg.Bindings = config.BindingsConfig{
		Enabled: true, CommandPrefix: "/", GroupCommand: "绑定群", UserCommand: "绑定QQ",
		GroupRebindCommand: "换绑群", UserRebindCommand: "换绑QQ", UserUnbindCommand: "解绑QQ",
		GrantAdminCommand: "设为管理员", RevokeAdminCommand: "取消管理员", ListAdminCommand: "管理员列表",
	}
	service, client := newTestService(t, cfg, nil, nil)
	send := func(id, memberID, content string) {
		data, _ := json.Marshal(qqapi.MessageEvent{
			ID: id, GroupOpenID: "group-openid", Content: content,
			Author: qqapi.EventAuthor{MemberOpenID: memberID, MemberRole: "MEMBER"},
		})
		if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{ID: "dispatch-" + id, T: "GROUP_MESSAGE_CREATE", D: data}); err != nil {
			t.Fatal(err)
		}
	}
	send("bootstrap", "first-admin", "/绑定QQ 3810714489")
	send("regular-bind", "regular-user", "/绑定QQ 1142595583")
	if service.store.IsAdministrator(1142595583) {
		t.Fatal("ordinary binding unexpectedly granted administrator permission")
	}
	if len(client.groupSends) != 2 || !strings.Contains(client.groupSends[1].Content, "绑定QQ成功") {
		t.Fatalf("ordinary QQ binding depended on administrator authorization: %#v", client.groupSends)
	}
}

func TestSendGroupMessageTranslatesAtImageAndPassiveReply(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	groups := []config.GroupMapping{{
		LegacyID: 123456,
		OpenID:   "group-openid",
		Members: []config.MemberMapping{{
			LegacyID: 778899,
			OpenID:   "member-openid",
		}},
	}}
	service, client := newTestService(t, cfg, groups, nil)
	quote := service.tracker.Track("official-incoming", "group", "group-openid")
	image := base64.StdEncoding.EncodeToString([]byte("image-data"))
	content, _ := json.Marshal(map[string]any{
		"target": 123456,
		"quote":  quote,
		"messageChain": []any{
			map[string]any{"type": "Plain", "text": "你好 "},
			map[string]any{"type": "At", "target": 778899},
			map[string]any{"type": "AtAll"},
			map[string]any{"type": "Image", "base64": image},
		},
	})
	result, commandErr := service.Execute(context.Background(), "sendGroupMessage", content)
	if commandErr != nil {
		t.Fatal(commandErr)
	}
	if result.(map[string]any)["messageId"].(int64) <= 0 {
		t.Fatalf("unexpected send result: %#v", result)
	}
	if len(client.groupSends) != 2 || len(client.groupUploads) != 1 {
		t.Fatalf("expected text and image sends, got sends=%d uploads=%d", len(client.groupSends), len(client.groupUploads))
	}
	text := client.groupSends[0]
	if text.Content != "你好 <@member-openid><qqbot-at-everyone />" {
		t.Fatalf("unexpected translated content: %q", text.Content)
	}
	if text.MsgID != "official-incoming" || text.MsgSeq != 1 {
		t.Fatalf("unexpected first passive reply: %#v", text)
	}
	media := client.groupSends[1]
	if media.MsgID != "official-incoming" || media.MsgSeq != 2 || media.Media.FileInfo != "group-file-info" {
		t.Fatalf("unexpected media passive reply: %#v", media)
	}
}

func TestAtAllModeTextKeepsPlaceholder(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	cfg.Behavior.AtAllMode = config.AtAllModeText
	groups := []config.GroupMapping{{LegacyID: 123456, OpenID: "group-openid"}}
	service, client := newTestService(t, cfg, groups, nil)

	content, _ := json.Marshal(map[string]any{
		"target":       123456,
		"messageChain": []any{map[string]any{"type": "AtAll"}},
	})
	if _, commandErr := service.Execute(context.Background(), "sendGroupMessage", content); commandErr != nil {
		t.Fatal(commandErr)
	}
	if len(client.groupSends) != 1 || client.groupSends[0].Content != "@全体成员（不支持）" {
		t.Fatalf("text fallback was not applied: %#v", client.groupSends)
	}
}

func TestAtUserMarkdownModeSendsMarkdownMessage(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	cfg.Behavior.AtUserMode = config.AtUserModeMarkdown
	groups := []config.GroupMapping{{
		LegacyID: 123456,
		OpenID:   "group-openid",
		Members:  []config.MemberMapping{{LegacyID: 778899, OpenID: "member-openid"}},
	}}
	service, client := newTestService(t, cfg, groups, nil)

	content, _ := json.Marshal(map[string]any{
		"target": 123456,
		"messageChain": []any{
			map[string]any{"type": "Plain", "text": "开播了 "},
			map[string]any{"type": "At", "target": 778899},
		},
	})
	if _, commandErr := service.Execute(context.Background(), "sendGroupMessage", content); commandErr != nil {
		t.Fatal(commandErr)
	}
	if len(client.groupSends) != 1 {
		t.Fatalf("expected one send, got %d", len(client.groupSends))
	}
	request := client.groupSends[0]
	if request.MsgType != qqapi.MsgTypeMarkdown || request.Markdown == nil {
		t.Fatalf("expected markdown send, got %#v", request)
	}
	if request.Content != "" {
		t.Fatalf("markdown send must not carry plain content: %q", request.Content)
	}
	if request.Markdown.Content != `开播了 <qqbot-at-user id="member-openid" />` {
		t.Fatalf("unexpected markdown content: %q", request.Markdown.Content)
	}
}

func TestSetBotPermissionCommandDrivesMiraiGroupPermission(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	cfg.Bindings.Enabled = true
	cfg.Bindings.CommandPrefix = "/"
	cfg.Bindings.BotPermissionCommand = "设置机器人权限"
	cfg.Bindings.GroupCommand = "绑定群"
	cfg.Bindings.UserCommand = "绑定QQ"
	cfg.Bindings.GroupRebindCommand = "换绑群"
	cfg.Bindings.UserRebindCommand = "换绑QQ"
	cfg.Bindings.UserUnbindCommand = "解绑QQ"
	cfg.Bindings.GrantAdminCommand = "设为管理员"
	cfg.Bindings.RevokeAdminCommand = "取消管理员"
	cfg.Bindings.ListAdminCommand = "管理员列表"
	groups := []config.GroupMapping{{LegacyID: 123456, OpenID: "group-openid"}}
	service, client := newTestService(t, cfg, groups, nil)

	send := func(openID, role, text string) {
		data, _ := json.Marshal(qqapi.MessageEvent{
			ID:          "msg-" + text,
			Content:     text,
			Author:      qqapi.EventAuthor{ID: openID, MemberOpenID: openID, MemberRole: role},
			GroupOpenID: "group-openid",
		})
		if err := service.HandleGateway(context.Background(), qqapi.GatewayPayload{ID: "d-" + text, T: "GROUP_MESSAGE_CREATE", D: data}); err != nil {
			t.Fatalf("handle %q: %v", text, err)
		}
	}

	// 普通成员无权修改。
	send("member-a", "member", "/设置机器人权限 群主")
	if got := service.groupObject(service.storeSnapshotGroup(123456))["permission"]; got != "MEMBER" {
		t.Fatalf("ordinary member changed bot permission: %v", got)
	}
	// 群主可以修改。
	send("member-b", "owner", "/设置机器人权限 管理员")
	if got := service.groupObject(service.storeSnapshotGroup(123456))["permission"]; got != "ADMINISTRATOR" {
		t.Fatalf("owner could not raise bot permission: %v", got)
	}
	if len(client.groupSends) == 0 || !strings.Contains(client.groupSends[len(client.groupSends)-1].Content, "ADMINISTRATOR") {
		t.Fatalf("unexpected replies: %#v", client.groupSends)
	}
	// 管理员可以降回成员。
	send("member-c", "admin", "/设置机器人权限 成员")
	if got := service.groupObject(service.storeSnapshotGroup(123456))["permission"]; got != "MEMBER" {
		t.Fatalf("admin could not lower bot permission: %v", got)
	}
}

// SyncGroupBotPermissions 应把 bot_state 里的真实身份写进映射，
// 这样 StarBot 才知道机器人在该群是管理员、可以发 @全体成员。
func TestSyncGroupBotPermissionsUsesBotState(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	groups := []config.GroupMapping{
		{LegacyID: 111111, OpenID: "group-admin"},
		{LegacyID: 222222, OpenID: "group-member"},
		{LegacyID: 333333, OpenID: "group-unknown", BotPermission: "OWNER"},
		{LegacyID: 444444, OpenID: "group-error", BotPermission: "OWNER"},
	}
	service, client := newTestService(t, cfg, groups, nil)
	client.botStates = map[string]qqapi.GroupBotState{
		"group-admin":   {MemberRole: "admin"},
		"group-member":  {MemberRole: "member"},
		"group-unknown": {MemberRole: "something-new"},
	}

	service.SyncGroupBotPermissions(context.Background())

	if got := service.storeSnapshotGroup(111111).BotPermission; got != "ADMINISTRATOR" {
		t.Fatalf("admin group should be ADMINISTRATOR, got %q", got)
	}
	if got := service.storeSnapshotGroup(222222).BotPermission; got != "MEMBER" {
		t.Fatalf("member group should be MEMBER, got %q", got)
	}
	// 未知取值不覆盖已有声明，避免误降级。
	if got := service.storeSnapshotGroup(333333).BotPermission; got != "OWNER" {
		t.Fatalf("unknown role must not overwrite, got %q", got)
	}
	// 查询失败的群保持原值。
	if got := service.storeSnapshotGroup(444444).BotPermission; got != "OWNER" {
		t.Fatalf("failed lookup must not change permission, got %q", got)
	}
	if got := service.groupObject(service.storeSnapshotGroup(111111))["permission"]; got != "ADMINISTRATOR" {
		t.Fatalf("mirai group permission not raised: %v", got)
	}
}

func TestMuteAndUnmuteMapToOfficialRestrictSetting(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	groups := []config.GroupMapping{{
		LegacyID: 123456,
		OpenID:   "group-openid",
		Members:  []config.MemberMapping{{LegacyID: 778899, OpenID: "member-openid"}},
	}}
	service, client := newTestService(t, cfg, groups, nil)

	content, _ := json.Marshal(map[string]any{"target": 123456, "memberId": 778899, "time": 1080})
	if _, commandErr := service.Execute(context.Background(), "mute", content); commandErr != nil {
		t.Fatal(commandErr)
	}
	if len(client.mutes) != 1 {
		t.Fatalf("expected one mute call, got %d", len(client.mutes))
	}
	call := client.mutes[0]
	if call.groupOpenID != "group-openid" || call.members[0].Op != "add" || call.members[0].MemberOpenID != "member-openid" {
		t.Fatalf("unexpected mute payload: %#v", call)
	}
	expire, err := time.Parse(time.RFC3339, call.members[0].MuteExpireAt)
	if err != nil {
		t.Fatalf("mute_expire_at is not RFC3339: %q", call.members[0].MuteExpireAt)
	}
	if delta := time.Until(expire); delta < 17*time.Minute || delta > 19*time.Minute {
		t.Fatalf("unexpected mute duration: %s", delta)
	}

	if _, commandErr := service.Execute(context.Background(), "unmute", content); commandErr != nil {
		t.Fatal(commandErr)
	}
	if len(client.mutes) != 2 || client.mutes[1].members[0].Op != "del" {
		t.Fatalf("unexpected unmute payload: %#v", client.mutes)
	}

	// 机器人不能被禁言自己。
	botContent, _ := json.Marshal(map[string]any{"target": 123456, "memberId": cfg.Mirai.Account, "time": 60})
	_, commandErr := service.Execute(context.Background(), "mute", botContent)
	if commandErr == nil || commandErr.Code != 10 {
		t.Fatalf("expected permission error for muting the bot itself, got %#v", commandErr)
	}

	// 未观察到的成员不能被禁言。
	strangerContent, _ := json.Marshal(map[string]any{"target": 123456, "memberId": 111, "time": 60})
	_, commandErr = service.Execute(context.Background(), "mute", strangerContent)
	if commandErr == nil || commandErr.Code != 5 {
		t.Fatalf("expected unknown target for unmapped member, got %#v", commandErr)
	}
}

func (s *Service) storeSnapshotGroup(legacyID int64) mapping.Group {
	group, _ := s.store.GroupByLegacy(legacyID)
	return group
}

func TestSendGroupMessageAutomaticallyUsesRecentInboundMessage(t *testing.T) {
	cfg := testConfig()
	cfg.Behavior.AcceptUnmappedGroups = false
	groups := []config.GroupMapping{{LegacyID: 123456, OpenID: "group-openid"}}
	service, client := newTestService(t, cfg, groups, nil)
	service.tracker.TrackIncoming("official-incoming", "group", "group-openid")

	content, _ := json.Marshal(map[string]any{
		"target":       123456,
		"messageChain": []any{map[string]any{"type": "Plain", "text": "帮助回复"}},
	})
	if _, commandErr := service.Execute(context.Background(), "sendGroupMessage", content); commandErr != nil {
		t.Fatal(commandErr)
	}
	if len(client.groupSends) != 1 {
		t.Fatalf("expected one send, got %d", len(client.groupSends))
	}
	request := client.groupSends[0]
	if request.MsgID != "official-incoming" || request.MsgSeq != 1 {
		t.Fatalf("recent inbound message was not used as passive reply: %#v", request)
	}
}

func TestDuplicateGatewayDispatchIsIgnored(t *testing.T) {
	service, _ := newTestService(t, testConfig(), nil, nil)
	count := 0
	service.SetPublisher(func(any) { count++ })
	data, _ := json.Marshal(qqapi.MessageEvent{
		ID: "message", Content: "hello", Author: qqapi.EventAuthor{UserOpenID: "user"},
	})
	payload := qqapi.GatewayPayload{ID: "dispatch", T: "C2C_MESSAGE_CREATE", D: data}
	if err := service.HandleGateway(context.Background(), payload); err != nil {
		t.Fatal(err)
	}
	if err := service.HandleGateway(context.Background(), payload); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("duplicate dispatch was published %d times", count)
	}
}
