package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadAppliesDefaultsAndExpandsEnvironment(t *testing.T) {
	t.Setenv("TEST_QQ_APP_ID", "app-123")
	t.Setenv("TEST_QQ_SECRET", "secret-456")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	data := []byte(`
qq:
  app_id: ${TEST_QQ_APP_ID}
  client_secret: ${TEST_QQ_SECRET}
mirai:
  account: 123456
`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.QQ.AppID != "app-123" || cfg.QQ.ClientSecret != "secret-456" {
		t.Fatalf("environment values were not expanded: %#v", cfg.QQ)
	}
	if cfg.Server.Listen != "127.0.0.1:7827" {
		t.Fatalf("unexpected default listen address: %s", cfg.Server.Listen)
	}
	if cfg.QQ.Intents != groupAndC2CIntent {
		t.Fatalf("unexpected default intents: %d", cfg.QQ.Intents)
	}
	if cfg.Behavior.TargetSendInterval != 3100*time.Millisecond {
		t.Fatalf("unexpected target interval: %s", cfg.Behavior.TargetSendInterval)
	}
	if cfg.Behavior.AtAllMode != AtAllModeTag || cfg.Behavior.AtUserMode != AtUserModeLegacy {
		t.Fatalf("unexpected default at modes: %q/%q", cfg.Behavior.AtAllMode, cfg.Behavior.AtUserMode)
	}
	if cfg.Bindings.BotPermissionCommand != "设置机器人权限" {
		t.Fatalf("unexpected default bot permission command: %q", cfg.Bindings.BotPermissionCommand)
	}
}

func TestValidateRejectsUnknownAtModes(t *testing.T) {
	for _, behavior := range []BehaviorConfig{
		{AtAllMode: "everyone", AtUserMode: AtUserModeLegacy, BotPermission: "MEMBER"},
		{AtAllMode: AtAllModeTag, AtUserMode: "plaintext", BotPermission: "MEMBER"},
		{AtAllMode: AtAllModeTag, AtUserMode: AtUserModeLegacy, BotPermission: "ROOT"},
	} {
		cfg := defaults()
		cfg.QQ.AppID = "app"
		cfg.QQ.ClientSecret = "secret"
		cfg.Mirai.Account = 123
		cfg.Behavior.AtAllMode = behavior.AtAllMode
		cfg.Behavior.AtUserMode = behavior.AtUserMode
		cfg.Behavior.BotPermission = behavior.BotPermission
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected validation error for %#v", behavior)
		}
	}
}

func TestValidateRejectsDuplicateMappings(t *testing.T) {
	cfg := defaults()
	cfg.QQ.AppID = "app"
	cfg.QQ.ClientSecret = "secret"
	cfg.Mirai.Account = 123
	cfg.Mappings.Groups = []GroupMapping{
		{LegacyID: 1, OpenID: "one"},
		{LegacyID: 1, OpenID: "two"},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected duplicate mapping validation error")
	}
}

func TestValidateRejectsUnionOpenIDWithDifferentLegacyIDs(t *testing.T) {
	cfg := defaults()
	cfg.QQ.AppID = "app"
	cfg.QQ.ClientSecret = "secret"
	cfg.Mirai.Account = 123
	cfg.Mappings.Groups = []GroupMapping{{
		LegacyID: 1,
		OpenID:   "group",
		Members: []MemberMapping{{
			LegacyID:    10001,
			OpenID:      "member",
			UnionOpenID: "union-user",
		}},
	}}
	cfg.Mappings.Users = []UserMapping{{
		LegacyID:    10002,
		OpenID:      "user",
		UnionOpenID: "union-user",
	}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected union identity validation error")
	}
}

func TestExampleConfigLoads(t *testing.T) {
	t.Setenv("QQ_BOT_APP_ID", "app")
	t.Setenv("QQ_BOT_CLIENT_SECRET", "secret")
	t.Setenv("STARBRIDGE_ADMIN_TOKEN", "admin-token")
	cfg, err := Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mirai.Account != 900000001 || len(cfg.Mappings.Groups) != 0 || len(cfg.Mappings.Users) != 0 {
		t.Fatalf("unexpected example config: %#v", cfg)
	}
}
