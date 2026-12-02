package mapping

import (
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"starbridge/internal/config"
)

func TestExplicitGroupUserAndMemberMappings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	groups := []config.GroupMapping{{
		LegacyID: 123456,
		OpenID:   "group-openid",
		Name:     "测试群",
		Members: []config.MemberMapping{{
			LegacyID: 998877,
			OpenID:   "member-openid",
			Nickname: "成员",
		}},
	}}
	users := []config.UserMapping{{LegacyID: 112233, OpenID: "user-openid", Nickname: "主人"}}
	store, err := New(path, groups, users)
	if err != nil {
		t.Fatal(err)
	}

	group, ok := store.GroupByLegacy(123456)
	if !ok || group.OpenID != "group-openid" || !group.Configured {
		t.Fatalf("group mapping mismatch: %#v, %v", group, ok)
	}
	member, ok := store.MemberByLegacy(123456, 998877)
	if !ok || member.OpenID != "member-openid" || !member.Configured {
		t.Fatalf("member mapping mismatch: %#v, %v", member, ok)
	}
	user, ok := store.UserByLegacy(112233)
	if !ok || user.OpenID != "user-openid" || !user.Configured {
		t.Fatalf("user mapping mismatch: %#v, %v", user, ok)
	}
}

func TestObservedAliasesAreStableAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	store, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	group, _, err := store.ObserveGroup("new-group", "新群")
	if err != nil {
		t.Fatal(err)
	}
	member, err := store.ObserveMember("new-group", "new-member", "", "小明", "admin")
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.ObserveUser("new-user", "", "小红")
	if err != nil {
		t.Fatal(err)
	}

	reloaded, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotGroup, ok := reloaded.GroupByOpenID("new-group")
	if !ok || gotGroup.LegacyID != group.LegacyID {
		t.Fatalf("group alias changed after restart: %d -> %d", group.LegacyID, gotGroup.LegacyID)
	}
	gotMember, ok := reloaded.MemberByLegacy(group.LegacyID, member.LegacyID)
	if !ok || gotMember.OpenID != "new-member" {
		t.Fatalf("member alias was not persisted: %#v", gotMember)
	}
	gotUser, ok := reloaded.UserByLegacy(user.LegacyID)
	if !ok || gotUser.OpenID != "new-user" {
		t.Fatalf("user alias was not persisted: %#v", gotUser)
	}
}

func TestAdministratorsPersistAndLastAdministratorCannotBeRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	store, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.ObserveUser("admin-openid", "", "管理员")
	if err != nil {
		t.Fatal(err)
	}
	user, err = store.BindUser(user.OpenID, 10001)
	if err != nil {
		t.Fatal(err)
	}
	promoted, err := store.EnsureFirstAdministrator(user.LegacyID)
	if err != nil || !promoted {
		t.Fatalf("bootstrap administrator failed: promoted=%v err=%v", promoted, err)
	}
	if err := store.RevokeAdministrator(10001); err == nil {
		t.Fatal("last administrator removal was allowed")
	}

	reloaded, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.IsAdministrator(10001) {
		t.Fatal("administrator did not persist")
	}
}

func TestUnionOpenIDSharesBindingAliasAcrossScenes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	store, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	groupOne, _, _ := store.ObserveGroup("group-one", "群一")
	groupTwo, _, _ := store.ObserveGroup("group-two", "群二")
	memberOne, err := store.ObserveMember("group-one", "member-one", "union-user", "小明", "member")
	if err != nil {
		t.Fatal(err)
	}
	memberTwo, err := store.ObserveMember("group-two", "member-two", "union-user", "小明", "member")
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.ObserveUser("user-openid", "union-user", "小明")
	if err != nil {
		t.Fatal(err)
	}
	if memberOne.LegacyID != memberTwo.LegacyID || memberOne.LegacyID != user.LegacyID {
		t.Fatalf("union identity aliases differ: group1=%d group2=%d c2c=%d", memberOne.LegacyID, memberTwo.LegacyID, user.LegacyID)
	}
	if _, ok := store.MemberByLegacy(groupOne.LegacyID, user.LegacyID); !ok {
		t.Fatal("shared alias was not resolvable in group one")
	}
	if _, ok := store.MemberByLegacy(groupTwo.LegacyID, user.LegacyID); !ok {
		t.Fatal("shared alias was not resolvable in group two")
	}
}

func TestConfiguredLegacyIDWinsForUIDBindingAcrossScenes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	groups := []config.GroupMapping{{
		LegacyID: 123456,
		OpenID:   "group",
		Members: []config.MemberMapping{{
			LegacyID:    998877,
			OpenID:      "member",
			UnionOpenID: "union-user",
		}},
	}}
	users := []config.UserMapping{{
		LegacyID:    998877,
		OpenID:      "user",
		UnionOpenID: "union-user",
	}}
	store, err := New(path, groups, users)
	if err != nil {
		t.Fatal(err)
	}

	member, err := store.ObserveMember("group", "member", "union-user", "绑定用户", "member")
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.ObserveUser("user", "union-user", "绑定用户")
	if err != nil {
		t.Fatal(err)
	}
	if member.LegacyID != 998877 || user.LegacyID != 998877 {
		t.Fatalf("old QQ number was not preserved: member=%d user=%d", member.LegacyID, user.LegacyID)
	}
}

func TestRejectsConflictingConfiguredUnionIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	groups := []config.GroupMapping{{
		LegacyID: 123456,
		OpenID:   "group",
		Members: []config.MemberMapping{{
			LegacyID:    111111,
			OpenID:      "member",
			UnionOpenID: "same-union",
		}},
	}}
	users := []config.UserMapping{{
		LegacyID:    222222,
		OpenID:      "user",
		UnionOpenID: "same-union",
	}}
	if _, err := New(path, groups, users); err == nil {
		t.Fatal("expected conflicting union identity error")
	}
}

func TestConfiguredFlagsFollowCurrentConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	groups := []config.GroupMapping{{LegacyID: 123456, OpenID: "group"}}
	users := []config.UserMapping{{LegacyID: 998877, OpenID: "user"}}
	if _, err := New(path, groups, users); err != nil {
		t.Fatal(err)
	}

	reloaded, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.ConfiguredGroups()) != 0 || len(reloaded.ConfiguredUsers()) != 0 {
		t.Fatal("removed YAML mappings remained configured in persisted state")
	}
	group, ok := reloaded.GroupByOpenID("group")
	if !ok || group.Configured {
		t.Fatalf("observed group state was not retained correctly: %#v", group)
	}
	if user, ok := reloaded.UserByLegacy(998877); !ok || user.Configured {
		t.Fatalf("observed user state was not retained correctly: %#v", user)
	}
}

func TestRuntimeBindingsPersistAcrossFileRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	store, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ObserveGroup("group-openid", "测试群"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ObserveMember("group-openid", "member-openid", "union-openid", "用户", "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ObserveUser("user-openid", "union-openid", "用户"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindGroup("group-openid", 123456789); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindMember("group-openid", "member-openid", 99887766); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RebindGroup("group-openid", 123456790); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RebindMember("group-openid", "member-openid", 99887767); err != nil {
		t.Fatal(err)
	}

	reloaded, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	group, ok := reloaded.GroupByLegacy(123456790)
	if !ok || !group.Configured || !group.Bound {
		t.Fatalf("runtime group binding did not persist: %#v", group)
	}
	member, ok := reloaded.MemberByLegacy(123456790, 99887767)
	if !ok || !member.Configured || !member.Bound {
		t.Fatalf("runtime member binding did not persist: %#v", member)
	}
	user, ok := reloaded.UserByLegacy(99887767)
	if !ok || !user.Configured || !user.Bound {
		t.Fatalf("union identity was not propagated to C2C: %#v", user)
	}
}

func TestChatRebindCannotOverrideYAMLMapping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	store, err := New(path, []config.GroupMapping{{LegacyID: 123456, OpenID: "group"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RebindGroup("group", 654321); err == nil {
		t.Fatal("expected YAML group mapping rebind to be rejected")
	}
}

func TestRedisMappingPersistence(t *testing.T) {
	server := miniredis.RunT(t)
	options := config.MappingRedisConfig{
		Address: server.Addr(),
		Key:     "starbridge:test:mappings",
	}
	store, err := NewRedis(options, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ObserveGroup("group-openid", "Redis 群"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindGroup("group-openid", 55667788); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reloaded, err := NewRedis(options, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	group, ok := reloaded.GroupByLegacy(55667788)
	if !ok || group.OpenID != "group-openid" || !group.Bound {
		t.Fatalf("Redis mapping did not persist: %#v", group)
	}
	if !server.Exists(options.Key) {
		t.Fatal("versioned Redis mapping key was not written")
	}
}

func TestRedisImportsExistingFileWhenKeyIsMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mappings.json")
	fileStore, err := New(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fileStore.ObserveGroup("imported-openid", "待迁移群"); err != nil {
		t.Fatal(err)
	}
	if _, err := fileStore.BindGroup("imported-openid", 77889900); err != nil {
		t.Fatal(err)
	}

	server := miniredis.RunT(t)
	options := config.MappingRedisConfig{Address: server.Addr(), Key: "starbridge:import"}
	redisStore, err := NewRedis(options, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer redisStore.Close()
	group, ok := redisStore.GroupByLegacy(77889900)
	if !ok || group.OpenID != "imported-openid" {
		t.Fatalf("file mapping was not imported into Redis: %#v", group)
	}
	if !server.Exists(options.Key) {
		t.Fatal("imported mapping was not committed to Redis")
	}
}
