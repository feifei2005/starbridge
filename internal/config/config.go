package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const groupAndC2CIntent = uint32(1 << 25)

type Config struct {
	Server         ServerConfig         `yaml:"server"`
	QQ             QQConfig             `yaml:"qq"`
	Mirai          MiraiConfig          `yaml:"mirai"`
	Mappings       MappingsConfig       `yaml:"mappings"`
	Behavior       BehaviorConfig       `yaml:"behavior"`
	Bindings       BindingsConfig       `yaml:"bindings"`
	MappingStorage MappingStorageConfig `yaml:"mapping_storage"`
}

type ServerConfig struct {
	Listen     string `yaml:"listen"`
	AdminToken string `yaml:"admin_token"`
	StateFile  string `yaml:"state_file"`
}

type QQConfig struct {
	AppID        string `yaml:"app_id"`
	ClientSecret string `yaml:"client_secret"`
	APIBase      string `yaml:"api_base"`
	TokenURL     string `yaml:"token_url"`
	GatewayURL   string `yaml:"gateway_url"`
	Intents      uint32 `yaml:"intents"`
}

type MiraiConfig struct {
	Account   int64  `yaml:"account"`
	VerifyKey string `yaml:"verify_key"`
}

type MappingsConfig struct {
	Groups []GroupMapping `yaml:"groups"`
	Users  []UserMapping  `yaml:"users"`
}

type GroupMapping struct {
	LegacyID      int64           `yaml:"legacy_id"`
	OpenID        string          `yaml:"openid"`
	Name          string          `yaml:"name"`
	BotPermission string          `yaml:"bot_permission"`
	Members       []MemberMapping `yaml:"members"`
}

type UserMapping struct {
	LegacyID    int64  `yaml:"legacy_id"`
	OpenID      string `yaml:"openid"`
	UnionOpenID string `yaml:"union_openid"`
	Nickname    string `yaml:"nickname"`
}

type MemberMapping struct {
	LegacyID    int64  `yaml:"legacy_id"`
	OpenID      string `yaml:"openid"`
	UnionOpenID string `yaml:"union_openid"`
	Nickname    string `yaml:"nickname"`
	Role        string `yaml:"role"`
}

type BindingsConfig struct {
	Enabled              bool   `yaml:"enabled"`
	GroupAdminOnly       bool   `yaml:"group_admin_only"`
	CommandPrefix        string `yaml:"command_prefix"`
	GroupCommand         string `yaml:"group_command"`
	UserCommand          string `yaml:"user_command"`
	GroupRebindCommand   string `yaml:"group_rebind_command"`
	UserRebindCommand    string `yaml:"user_rebind_command"`
	UserUnbindCommand    string `yaml:"user_unbind_command"`
	GrantAdminCommand    string `yaml:"grant_admin_command"`
	RevokeAdminCommand   string `yaml:"revoke_admin_command"`
	ListAdminCommand     string `yaml:"list_admin_command"`
	BotPermissionCommand string `yaml:"bot_permission_command"`
}

type MappingStorageConfig struct {
	Type  string             `yaml:"type"`
	Redis MappingRedisConfig `yaml:"redis"`
}

type MappingRedisConfig struct {
	Address  string `yaml:"address"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
	Key      string `yaml:"key"`
}

type BehaviorConfig struct {
	AcceptUnmappedGroups  bool          `yaml:"accept_unmapped_groups"`
	AtAllMode             string        `yaml:"at_all_mode"`
	AtAllText             string        `yaml:"at_all_text"`
	AtUserMode            string        `yaml:"at_user_mode"`
	BotPermission         string        `yaml:"bot_permission"`
	UnknownAtFormat       string        `yaml:"unknown_at_format"`
	PassiveReplyWindow    time.Duration `yaml:"-"`
	GlobalSendInterval    time.Duration `yaml:"-"`
	TargetSendInterval    time.Duration `yaml:"-"`
	PassiveReplyWindowRaw string        `yaml:"passive_reply_window"`
	GlobalSendIntervalRaw string        `yaml:"global_send_interval"`
	TargetSendIntervalRaw string        `yaml:"target_send_interval"`
}

// AtAllMode* 控制 mirai AtAll 元素如何映射到 QQ 官方消息。
const (
	// AtAllModeTag 使用 <qqbot-at-everyone /> 标签（20261026 起支持，需机器人为群管理员）。
	AtAllModeTag = "tag"
	// AtAllModeText 用固定文案替代（旧行为，机器人无 @全体 能力时使用）。
	AtAllModeText = "text"
	// AtAllModeOff 直接丢弃 @全体 元素。
	AtAllModeOff = "off"
)

// AtUserMode* 控制 mirai At 元素如何映射到 QQ 官方消息。
const (
	// AtUserModeLegacy 使用 <@member_openid>，当前仍可用但官方标记为即将弃用。
	AtUserModeLegacy = "legacy"
	// AtUserModeMarkdown 使用 <qqbot-at-user id="" />，群聊下必须走 markdown 消息。
	AtUserModeMarkdown = "markdown"
)

func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	data = []byte(os.ExpandEnv(string(data)))
	cfg := defaults()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.parseDurations(); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func defaults() Config {
	return Config{
		Server: ServerConfig{
			Listen:    "127.0.0.1:7827",
			StateFile: "data/mappings.json",
		},
		QQ: QQConfig{
			APIBase:  "https://api.bot.qq.com",
			TokenURL: "https://api.bot.qq.com/app/getAppAccessToken",
			Intents:  groupAndC2CIntent,
		},
		Mirai: MiraiConfig{VerifyKey: "StarBot"},
		Behavior: BehaviorConfig{
			AtAllMode:             AtAllModeTag,
			AtAllText:             "@全体成员（QQ 官方机器人不支持 @全体）",
			AtUserMode:            AtUserModeLegacy,
			BotPermission:         "MEMBER",
			UnknownAtFormat:       "@%d",
			PassiveReplyWindowRaw: "30s",
			GlobalSendIntervalRaw: "1.1s",
			TargetSendIntervalRaw: "3.1s",
		},
		Bindings: BindingsConfig{
			Enabled:              true,
			GroupAdminOnly:       true,
			CommandPrefix:        "/",
			GroupCommand:         "绑定群",
			UserCommand:          "绑定QQ",
			GroupRebindCommand:   "换绑群",
			UserRebindCommand:    "换绑QQ",
			UserUnbindCommand:    "解绑QQ",
			GrantAdminCommand:    "设为管理员",
			RevokeAdminCommand:   "取消管理员",
			ListAdminCommand:     "管理员列表",
			BotPermissionCommand: "设置机器人权限",
		},
		MappingStorage: MappingStorageConfig{
			Type: "file",
			Redis: MappingRedisConfig{
				Address: "127.0.0.1:6379",
				Key:     "starbridge:mappings:v1",
			},
		},
	}
}

func (c *Config) parseDurations() error {
	var err error
	c.Behavior.PassiveReplyWindow, err = parseDuration("behavior.passive_reply_window", c.Behavior.PassiveReplyWindowRaw)
	if err != nil {
		return err
	}
	c.Behavior.GlobalSendInterval, err = parseDuration("behavior.global_send_interval", c.Behavior.GlobalSendIntervalRaw)
	if err != nil {
		return err
	}
	c.Behavior.TargetSendInterval, err = parseDuration("behavior.target_send_interval", c.Behavior.TargetSendIntervalRaw)
	return err
}

func parseDuration(name, value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", name, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s must not be negative", name)
	}
	return d, nil
}

func (c Config) Validate() error {
	var problems []string
	unionIDs := make(map[string]int64)
	if strings.TrimSpace(c.Server.Listen) == "" {
		problems = append(problems, "server.listen is required")
	}
	if strings.TrimSpace(c.Server.StateFile) == "" {
		problems = append(problems, "server.state_file is required")
	}
	if strings.TrimSpace(c.QQ.AppID) == "" {
		problems = append(problems, "qq.app_id is required")
	}
	if strings.TrimSpace(c.QQ.ClientSecret) == "" {
		problems = append(problems, "qq.client_secret is required")
	}
	if strings.TrimSpace(c.QQ.APIBase) == "" {
		problems = append(problems, "qq.api_base is required")
	}
	if strings.TrimSpace(c.QQ.TokenURL) == "" {
		problems = append(problems, "qq.token_url is required")
	}
	if c.QQ.Intents == 0 {
		problems = append(problems, "qq.intents must include at least one event intent")
	}
	if c.Mirai.Account <= 0 {
		problems = append(problems, "mirai.account must be a positive integer alias")
	}
	if c.Mirai.VerifyKey == "" {
		problems = append(problems, "mirai.verify_key is required")
	}
	switch strings.ToLower(strings.TrimSpace(c.Behavior.AtAllMode)) {
	case AtAllModeTag, AtAllModeText, AtAllModeOff:
	default:
		problems = append(problems, "behavior.at_all_mode must be tag, text, or off")
	}
	switch strings.ToLower(strings.TrimSpace(c.Behavior.AtUserMode)) {
	case AtUserModeLegacy, AtUserModeMarkdown:
	default:
		problems = append(problems, "behavior.at_user_mode must be legacy or markdown")
	}
	if normalizePermission(c.Behavior.BotPermission) == "" {
		problems = append(problems, "behavior.bot_permission must be MEMBER, ADMINISTRATOR, or OWNER")
	}
	switch strings.ToLower(strings.TrimSpace(c.MappingStorage.Type)) {
	case "file":
	case "redis":
		if strings.TrimSpace(c.MappingStorage.Redis.Address) == "" {
			problems = append(problems, "mapping_storage.redis.address is required")
		}
		if c.MappingStorage.Redis.DB < 0 {
			problems = append(problems, "mapping_storage.redis.db must not be negative")
		}
		if strings.TrimSpace(c.MappingStorage.Redis.Key) == "" {
			problems = append(problems, "mapping_storage.redis.key is required")
		}
	default:
		problems = append(problems, "mapping_storage.type must be file or redis")
	}
	if c.Bindings.Enabled {
		if strings.ContainsAny(c.Bindings.CommandPrefix, " \t\r\n") {
			problems = append(problems, "bindings.command_prefix must not contain whitespace")
		}
		if strings.TrimSpace(c.Bindings.GroupCommand) == "" {
			problems = append(problems, "bindings.group_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.UserCommand) == "" {
			problems = append(problems, "bindings.user_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.GroupRebindCommand) == "" {
			problems = append(problems, "bindings.group_rebind_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.UserRebindCommand) == "" {
			problems = append(problems, "bindings.user_rebind_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.UserUnbindCommand) == "" {
			problems = append(problems, "bindings.user_unbind_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.GrantAdminCommand) == "" {
			problems = append(problems, "bindings.grant_admin_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.RevokeAdminCommand) == "" {
			problems = append(problems, "bindings.revoke_admin_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.ListAdminCommand) == "" {
			problems = append(problems, "bindings.list_admin_command is required when bindings are enabled")
		}
		if strings.TrimSpace(c.Bindings.BotPermissionCommand) == "" {
			problems = append(problems, "bindings.bot_permission_command is required when bindings are enabled")
		}
	}

	groupIDs := make(map[int64]struct{}, len(c.Mappings.Groups))
	groupOpenIDs := make(map[string]struct{}, len(c.Mappings.Groups))
	for i, group := range c.Mappings.Groups {
		prefix := fmt.Sprintf("mappings.groups[%d]", i)
		if group.LegacyID <= 0 || group.OpenID == "" {
			problems = append(problems, prefix+" requires positive legacy_id and openid")
		}
		if _, ok := groupIDs[group.LegacyID]; ok {
			problems = append(problems, prefix+" duplicates legacy_id")
		}
		if _, ok := groupOpenIDs[group.OpenID]; ok {
			problems = append(problems, prefix+" duplicates openid")
		}
		groupIDs[group.LegacyID] = struct{}{}
		groupOpenIDs[group.OpenID] = struct{}{}
		if group.BotPermission != "" && normalizePermission(group.BotPermission) == "" {
			problems = append(problems, prefix+".bot_permission must be MEMBER, ADMINISTRATOR, or OWNER")
		}
		memberIDs := make(map[int64]struct{}, len(group.Members))
		memberOpenIDs := make(map[string]struct{}, len(group.Members))
		for j, member := range group.Members {
			memberPrefix := fmt.Sprintf("%s.members[%d]", prefix, j)
			if member.LegacyID <= 0 || member.OpenID == "" {
				problems = append(problems, memberPrefix+" requires positive legacy_id and openid")
			}
			if _, ok := memberIDs[member.LegacyID]; ok {
				problems = append(problems, memberPrefix+" duplicates legacy_id within the group")
			}
			if _, ok := memberOpenIDs[member.OpenID]; ok {
				problems = append(problems, memberPrefix+" duplicates openid within the group")
			}
			memberIDs[member.LegacyID] = struct{}{}
			memberOpenIDs[member.OpenID] = struct{}{}
			if member.Role != "" && normalizePermission(member.Role) == "" {
				problems = append(problems, memberPrefix+".role must be MEMBER, ADMINISTRATOR, or OWNER")
			}
			if member.UnionOpenID != "" {
				if legacyID, ok := unionIDs[member.UnionOpenID]; ok && legacyID != member.LegacyID {
					problems = append(problems, memberPrefix+".union_openid is assigned to another legacy_id")
				} else {
					unionIDs[member.UnionOpenID] = member.LegacyID
				}
			}
		}
	}

	userIDs := make(map[int64]struct{}, len(c.Mappings.Users))
	userOpenIDs := make(map[string]struct{}, len(c.Mappings.Users))
	for i, user := range c.Mappings.Users {
		prefix := fmt.Sprintf("mappings.users[%d]", i)
		if user.LegacyID <= 0 || user.OpenID == "" {
			problems = append(problems, prefix+" requires positive legacy_id and openid")
		}
		if _, ok := userIDs[user.LegacyID]; ok {
			problems = append(problems, prefix+" duplicates legacy_id")
		}
		if _, ok := userOpenIDs[user.OpenID]; ok {
			problems = append(problems, prefix+" duplicates openid")
		}
		userIDs[user.LegacyID] = struct{}{}
		userOpenIDs[user.OpenID] = struct{}{}
		if user.UnionOpenID != "" {
			if legacyID, ok := unionIDs[user.UnionOpenID]; ok && legacyID != user.LegacyID {
				problems = append(problems, prefix+".union_openid is assigned to another legacy_id")
			} else {
				unionIDs[user.UnionOpenID] = user.LegacyID
			}
		}
	}

	if len(problems) != 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func normalizePermission(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "MEMBER":
		return "MEMBER"
	case "ADMIN", "ADMINISTRATOR":
		return "ADMINISTRATOR"
	case "OWNER":
		return "OWNER"
	default:
		return ""
	}
}
