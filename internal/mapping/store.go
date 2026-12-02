package mapping

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"sync"
	"time"

	"starbridge/internal/config"
)

const (
	stateVersion   = 1
	dynamicIDFloor = int64(1_000_000_000_000)
	dynamicIDRange = int64(3_000_000_000_000_000_000)
)

type Group struct {
	LegacyID      int64             `json:"legacy_id"`
	OpenID        string            `json:"openid"`
	Name          string            `json:"name"`
	BotPermission string            `json:"bot_permission"`
	Configured    bool              `json:"configured"`
	Bound         bool              `json:"bound,omitempty"`
	LastSeen      time.Time         `json:"last_seen,omitempty"`
	Members       map[string]Member `json:"members,omitempty"`
}

type Member struct {
	LegacyID    int64     `json:"legacy_id"`
	OpenID      string    `json:"openid"`
	UnionOpenID string    `json:"union_openid,omitempty"`
	Nickname    string    `json:"nickname"`
	Permission  string    `json:"permission"`
	Configured  bool      `json:"configured"`
	Bound       bool      `json:"bound,omitempty"`
	LastSeen    time.Time `json:"last_seen,omitempty"`
}

type User struct {
	LegacyID    int64     `json:"legacy_id"`
	OpenID      string    `json:"openid"`
	UnionOpenID string    `json:"union_openid,omitempty"`
	Nickname    string    `json:"nickname"`
	Configured  bool      `json:"configured"`
	Bound       bool      `json:"bound,omitempty"`
	LastSeen    time.Time `json:"last_seen,omitempty"`
}

type Administrator struct {
	LegacyID  int64     `json:"legacy_id"`
	GrantedAt time.Time `json:"granted_at,omitempty"`
}

type state struct {
	Version        int                     `json:"version"`
	Groups         map[string]Group        `json:"groups"`
	Users          map[string]User         `json:"users"`
	Identities     map[string]int64        `json:"identities,omitempty"`
	Administrators map[int64]Administrator `json:"administrators,omitempty"`
}

type Snapshot struct {
	Version        int             `json:"version"`
	Groups         []Group         `json:"groups"`
	Users          []User          `json:"users"`
	Administrators []Administrator `json:"administrators,omitempty"`
}

type Store struct {
	mu          sync.RWMutex
	persistence statePersistence
	state       state
}

func New(path string, groups []config.GroupMapping, users []config.UserMapping) (*Store, error) {
	return newStore(newFilePersistence(path), groups, users)
}

func NewRedis(options config.MappingRedisConfig, fallbackFile string, groups []config.GroupMapping, users []config.UserMapping) (*Store, error) {
	persistence, err := newRedisPersistence(options, fallbackFile)
	if err != nil {
		return nil, err
	}
	store, err := newStore(persistence, groups, users)
	if err != nil {
		_ = persistence.Close()
		return nil, err
	}
	return store, nil
}

func newStore(persistence statePersistence, groups []config.GroupMapping, users []config.UserMapping) (*Store, error) {
	s := &Store{
		persistence: persistence,
		state: state{
			Version:        stateVersion,
			Groups:         make(map[string]Group),
			Users:          make(map[string]User),
			Identities:     make(map[string]int64),
			Administrators: make(map[int64]Administrator),
		},
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	if err := s.applyConfig(groups, users); err != nil {
		return nil, err
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	data, err := s.persistence.Load()
	if err != nil {
		return fmt.Errorf("read mapping state: %w", err)
	}
	if len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return fmt.Errorf("parse mapping state: %w", err)
	}
	if s.state.Version != stateVersion {
		return fmt.Errorf("unsupported mapping state version %d", s.state.Version)
	}
	if s.state.Groups == nil {
		s.state.Groups = make(map[string]Group)
	}
	if s.state.Users == nil {
		s.state.Users = make(map[string]User)
	}
	if s.state.Identities == nil {
		s.state.Identities = make(map[string]int64)
	}
	if s.state.Administrators == nil {
		s.state.Administrators = make(map[int64]Administrator)
	}
	for openID, group := range s.state.Groups {
		if group.Members == nil {
			group.Members = make(map[string]Member)
			s.state.Groups[openID] = group
		}
	}
	return nil
}

func (s *Store) applyConfig(groups []config.GroupMapping, users []config.UserMapping) error {
	// Configured is derived from the current YAML, while observed identities persist.
	for openID, group := range s.state.Groups {
		group.Configured = group.Bound
		for memberOpenID, member := range group.Members {
			member.Configured = member.Bound
			group.Members[memberOpenID] = member
		}
		s.state.Groups[openID] = group
	}
	for openID, user := range s.state.Users {
		user.Configured = user.Bound
		s.state.Users[openID] = user
	}

	groupLegacy := make(map[int64]string)
	for openID, group := range s.state.Groups {
		if group.Configured {
			groupLegacy[group.LegacyID] = openID
		}
	}
	for _, seed := range groups {
		if existing, ok := groupLegacy[seed.LegacyID]; ok && existing != seed.OpenID {
			return fmt.Errorf("group legacy id %d is already bound to another openid", seed.LegacyID)
		}
		group := s.state.Groups[seed.OpenID]
		if group.Members == nil {
			group.Members = make(map[string]Member)
		}
		group.LegacyID = seed.LegacyID
		group.OpenID = seed.OpenID
		group.Name = firstNonEmpty(seed.Name, group.Name, fmt.Sprintf("QQ群 %d", seed.LegacyID))
		group.BotPermission = normalizePermission(firstNonEmpty(seed.BotPermission, group.BotPermission, "MEMBER"))
		group.Configured = true

		memberLegacy := make(map[int64]string)
		for openID, member := range group.Members {
			memberLegacy[member.LegacyID] = openID
		}
		for _, memberSeed := range seed.Members {
			if existing, ok := memberLegacy[memberSeed.LegacyID]; ok && existing != memberSeed.OpenID {
				return fmt.Errorf("member legacy id %d in group %d is already bound to another openid", memberSeed.LegacyID, seed.LegacyID)
			}
			member := group.Members[memberSeed.OpenID]
			member.LegacyID = memberSeed.LegacyID
			member.OpenID = memberSeed.OpenID
			member.UnionOpenID = firstNonEmpty(memberSeed.UnionOpenID, member.UnionOpenID)
			member.Nickname = firstNonEmpty(memberSeed.Nickname, member.Nickname, fmt.Sprintf("用户 %d", memberSeed.LegacyID))
			member.Permission = normalizePermission(firstNonEmpty(memberSeed.Role, member.Permission, "MEMBER"))
			member.Configured = true
			group.Members[memberSeed.OpenID] = member
		}
		s.state.Groups[seed.OpenID] = group
		groupLegacy[seed.LegacyID] = seed.OpenID
	}

	userLegacy := make(map[int64]string)
	for openID, user := range s.state.Users {
		if user.Configured {
			userLegacy[user.LegacyID] = openID
		}
	}
	for _, seed := range users {
		if existing, ok := userLegacy[seed.LegacyID]; ok && existing != seed.OpenID {
			return fmt.Errorf("user legacy id %d is already bound to another openid", seed.LegacyID)
		}
		user := s.state.Users[seed.OpenID]
		user.LegacyID = seed.LegacyID
		user.OpenID = seed.OpenID
		user.UnionOpenID = firstNonEmpty(seed.UnionOpenID, user.UnionOpenID)
		user.Nickname = firstNonEmpty(seed.Nickname, user.Nickname, fmt.Sprintf("用户 %d", seed.LegacyID))
		user.Configured = true
		s.state.Users[seed.OpenID] = user
		userLegacy[seed.LegacyID] = seed.OpenID
	}
	return s.reconcileIdentitiesLocked()
}

func (s *Store) reconcileIdentitiesLocked() error {
	configured := make(map[string]int64)
	registerConfigured := func(unionOpenID string, legacyID int64) error {
		if unionOpenID == "" {
			return nil
		}
		if existing, ok := configured[unionOpenID]; ok && existing != legacyID {
			return fmt.Errorf("union_openid %q is configured with both legacy ids %d and %d", unionOpenID, existing, legacyID)
		}
		configured[unionOpenID] = legacyID
		return nil
	}
	for _, user := range s.state.Users {
		if user.Configured {
			if err := registerConfigured(user.UnionOpenID, user.LegacyID); err != nil {
				return err
			}
		}
	}
	for _, group := range s.state.Groups {
		for _, member := range group.Members {
			if member.Configured {
				if err := registerConfigured(member.UnionOpenID, member.LegacyID); err != nil {
					return err
				}
			}
		}
	}
	for unionOpenID, legacyID := range configured {
		s.state.Identities[unionOpenID] = legacyID
	}

	for openID, user := range s.state.Users {
		if user.UnionOpenID == "" {
			continue
		}
		canonical, ok := s.state.Identities[user.UnionOpenID]
		if !ok {
			canonical = user.LegacyID
			s.state.Identities[user.UnionOpenID] = canonical
		}
		if !user.Configured {
			user.LegacyID = canonical
			s.state.Users[openID] = user
		}
	}
	for groupOpenID, group := range s.state.Groups {
		for memberOpenID, member := range group.Members {
			if member.UnionOpenID == "" {
				continue
			}
			canonical, ok := s.state.Identities[member.UnionOpenID]
			if !ok {
				canonical = member.LegacyID
				s.state.Identities[member.UnionOpenID] = canonical
			}
			if !member.Configured {
				member.LegacyID = canonical
				group.Members[memberOpenID] = member
			}
		}
		s.state.Groups[groupOpenID] = group
	}
	return nil
}

func (s *Store) ObserveGroup(openID, name string) (Group, bool, error) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	group, existed := s.state.Groups[openID]
	if !existed {
		group = Group{
			LegacyID: s.dynamicIDLocked("group", openID, s.groupIDUsedLocked),
			OpenID:   openID,
			Name:     firstNonEmpty(name, "未绑定 QQ 群"),
			// 留空表示"尚未确认机器人本群身份"，由 bridge 侧回落到配置默认值。
			BotPermission: "",
			Members:       make(map[string]Member),
		}
	}
	group.Name = firstNonEmpty(name, group.Name, "未绑定 QQ 群")
	group.LastSeen = now
	s.state.Groups[openID] = group
	return group, existed, s.saveLocked()
}

func (s *Store) ObserveMember(groupOpenID, memberOpenID, unionOpenID, nickname, role string) (Member, error) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.state.Groups[groupOpenID]
	if !ok {
		return Member{}, fmt.Errorf("group openid %q is not observed", groupOpenID)
	}
	if group.Members == nil {
		group.Members = make(map[string]Member)
	}
	member, ok := group.Members[memberOpenID]
	if !ok {
		legacyID, identityExists := s.state.Identities[unionOpenID]
		if unionOpenID == "" || !identityExists {
			namespace := "member:" + groupOpenID
			if unionOpenID != "" {
				namespace = "identity"
			}
			key := memberOpenID
			used := func(id int64) bool {
				if unionOpenID != "" {
					return s.identityIDUsedLocked(id)
				}
				for _, candidate := range group.Members {
					if candidate.LegacyID == id {
						return true
					}
				}
				return false
			}
			if unionOpenID != "" {
				key = unionOpenID
			}
			legacyID = s.dynamicIDLocked(namespace, key, used)
			if unionOpenID != "" {
				s.state.Identities[unionOpenID] = legacyID
			}
		}
		member = Member{
			LegacyID:    legacyID,
			OpenID:      memberOpenID,
			UnionOpenID: unionOpenID,
		}
	} else if unionOpenID != "" {
		member.UnionOpenID = unionOpenID
		if canonical, exists := s.state.Identities[unionOpenID]; exists {
			if member.Configured && canonical != member.LegacyID {
				return Member{}, fmt.Errorf("configured member %d conflicts with union_openid %q legacy id %d", member.LegacyID, unionOpenID, canonical)
			}
			if !member.Configured {
				member.LegacyID = canonical
			}
		} else {
			s.state.Identities[unionOpenID] = member.LegacyID
		}
	}
	member.Nickname = firstNonEmpty(nickname, member.Nickname, fmt.Sprintf("用户 %d", member.LegacyID))
	member.Permission = normalizePermission(firstNonEmpty(role, member.Permission, "MEMBER"))
	member.LastSeen = now
	group.Members[memberOpenID] = member
	group.LastSeen = now
	s.state.Groups[groupOpenID] = group
	return member, s.saveLocked()
}

func (s *Store) ObserveUser(openID, unionOpenID, nickname string) (User, error) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.state.Users[openID]
	if !ok {
		legacyID, identityExists := s.state.Identities[unionOpenID]
		if unionOpenID == "" || !identityExists {
			namespace := "user"
			key := openID
			used := s.userIDUsedLocked
			if unionOpenID != "" {
				namespace = "identity"
				key = unionOpenID
				used = s.identityIDUsedLocked
			}
			legacyID = s.dynamicIDLocked(namespace, key, used)
			if unionOpenID != "" {
				s.state.Identities[unionOpenID] = legacyID
			}
		}
		user = User{
			LegacyID:    legacyID,
			OpenID:      openID,
			UnionOpenID: unionOpenID,
		}
	} else if unionOpenID != "" {
		user.UnionOpenID = unionOpenID
		if canonical, exists := s.state.Identities[unionOpenID]; exists {
			if user.Configured && canonical != user.LegacyID {
				return User{}, fmt.Errorf("configured user %d conflicts with union_openid %q legacy id %d", user.LegacyID, unionOpenID, canonical)
			}
			if !user.Configured {
				user.LegacyID = canonical
			}
		} else {
			s.state.Identities[unionOpenID] = user.LegacyID
		}
	}
	user.Nickname = firstNonEmpty(nickname, user.Nickname, fmt.Sprintf("用户 %d", user.LegacyID))
	user.LastSeen = now
	s.state.Users[openID] = user
	return user, s.saveLocked()
}

func (s *Store) BindGroup(openID string, legacyID int64) (Group, error) {
	if legacyID <= 0 || legacyID >= dynamicIDFloor {
		return Group{}, fmt.Errorf("group number must be between 1 and %d", dynamicIDFloor-1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.state.Groups[openID]
	if !ok {
		return Group{}, fmt.Errorf("group openid %q has not been observed", openID)
	}
	if group.Configured && group.LegacyID != legacyID {
		return Group{}, fmt.Errorf("current group is already bound to %d", group.LegacyID)
	}
	if group.Configured {
		return cloneGroup(group), nil
	}
	for candidateOpenID, candidate := range s.state.Groups {
		if candidateOpenID != openID && candidate.Configured && candidate.LegacyID == legacyID {
			return Group{}, fmt.Errorf("group number %d is already bound to another group", legacyID)
		}
	}
	group.LegacyID = legacyID
	group.Configured = true
	group.Bound = true
	s.state.Groups[openID] = group
	if err := s.saveLocked(); err != nil {
		return Group{}, err
	}
	return cloneGroup(group), nil
}

func (s *Store) BindMember(groupOpenID, memberOpenID string, legacyID int64) (Member, error) {
	if legacyID <= 0 || legacyID >= dynamicIDFloor {
		return Member{}, fmt.Errorf("QQ number must be between 1 and %d", dynamicIDFloor-1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.state.Groups[groupOpenID]
	if !ok {
		return Member{}, fmt.Errorf("group openid %q has not been observed", groupOpenID)
	}
	member, ok := group.Members[memberOpenID]
	if !ok {
		return Member{}, fmt.Errorf("member openid %q has not been observed", memberOpenID)
	}
	if member.Configured && member.LegacyID != legacyID {
		return Member{}, fmt.Errorf("current member is already bound to %d", member.LegacyID)
	}
	if member.Configured {
		return member, nil
	}
	for candidateOpenID, candidate := range group.Members {
		if candidateOpenID != memberOpenID && candidate.Configured && candidate.LegacyID == legacyID {
			return Member{}, fmt.Errorf("QQ number %d is already bound to another member in this group", legacyID)
		}
	}
	if err := s.validateIdentityBindingLocked(member.UnionOpenID, legacyID); err != nil {
		return Member{}, err
	}
	member.LegacyID = legacyID
	member.Configured = true
	member.Bound = true
	group.Members[memberOpenID] = member
	s.state.Groups[groupOpenID] = group
	s.propagateIdentityBindingLocked(member.UnionOpenID, legacyID)
	if err := s.saveLocked(); err != nil {
		return Member{}, err
	}
	return member, nil
}

func (s *Store) BindUser(openID string, legacyID int64) (User, error) {
	if legacyID <= 0 || legacyID >= dynamicIDFloor {
		return User{}, fmt.Errorf("QQ number must be between 1 and %d", dynamicIDFloor-1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.state.Users[openID]
	if !ok {
		return User{}, fmt.Errorf("user openid %q has not been observed", openID)
	}
	if user.Configured && user.LegacyID != legacyID {
		return User{}, fmt.Errorf("current user is already bound to %d", user.LegacyID)
	}
	if user.Configured {
		return user, nil
	}
	for candidateOpenID, candidate := range s.state.Users {
		if candidateOpenID != openID && candidate.Configured && candidate.LegacyID == legacyID {
			return User{}, fmt.Errorf("QQ number %d is already bound to another user", legacyID)
		}
	}
	if err := s.validateIdentityBindingLocked(user.UnionOpenID, legacyID); err != nil {
		return User{}, err
	}
	user.LegacyID = legacyID
	user.Configured = true
	user.Bound = true
	s.state.Users[openID] = user
	s.propagateIdentityBindingLocked(user.UnionOpenID, legacyID)
	if err := s.saveLocked(); err != nil {
		return User{}, err
	}
	return user, nil
}

// EnsureFirstAdministrator promotes the first chat-bound user and is idempotent.
func (s *Store) EnsureFirstAdministrator(legacyID int64) (bool, error) {
	if legacyID <= 0 {
		return false, fmt.Errorf("administrator QQ number must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.state.Administrators) != 0 {
		return false, nil
	}
	if !s.boundIDExistsLocked(legacyID) {
		return false, fmt.Errorf("QQ number %d is not bound", legacyID)
	}
	s.state.Administrators[legacyID] = Administrator{LegacyID: legacyID, GrantedAt: time.Now().UTC()}
	return true, s.saveLocked()
}

func (s *Store) IsAdministrator(legacyID int64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.state.Administrators[legacyID]
	return ok
}

func (s *Store) Administrators() []Administrator {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Administrator, 0, len(s.state.Administrators))
	for _, admin := range s.state.Administrators {
		result = append(result, admin)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].LegacyID < result[j].LegacyID })
	return result
}

func (s *Store) AdministratorCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.state.Administrators)
}

func (s *Store) GrantAdministrator(legacyID int64) error {
	if legacyID <= 0 {
		return fmt.Errorf("administrator QQ number must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Administrators[legacyID]; ok {
		return nil
	}
	s.state.Administrators[legacyID] = Administrator{LegacyID: legacyID, GrantedAt: time.Now().UTC()}
	return s.saveLocked()
}

func (s *Store) RevokeAdministrator(legacyID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Administrators[legacyID]; !ok {
		return fmt.Errorf("QQ number %d is not a global administrator", legacyID)
	}
	if len(s.state.Administrators) <= 1 {
		return fmt.Errorf("cannot remove the last global administrator")
	}
	delete(s.state.Administrators, legacyID)
	return s.saveLocked()
}

func (s *Store) boundIDExistsLocked(legacyID int64) bool {
	for _, user := range s.state.Users {
		if user.Configured && user.LegacyID == legacyID {
			return true
		}
	}
	for _, group := range s.state.Groups {
		for _, member := range group.Members {
			if member.Configured && member.LegacyID == legacyID {
				return true
			}
		}
	}
	return false
}

func (s *Store) RebindGroup(openID string, legacyID int64) (Group, error) {
	if legacyID <= 0 || legacyID >= dynamicIDFloor {
		return Group{}, fmt.Errorf("group number must be between 1 and %d", dynamicIDFloor-1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.state.Groups[openID]
	if !ok {
		return Group{}, fmt.Errorf("group openid %q has not been observed", openID)
	}
	if !group.Bound {
		return Group{}, fmt.Errorf("current group was not bound by chat command and cannot be changed here")
	}
	if group.LegacyID == legacyID {
		return cloneGroup(group), nil
	}
	for candidateOpenID, candidate := range s.state.Groups {
		if candidateOpenID != openID && candidate.Configured && candidate.LegacyID == legacyID {
			return Group{}, fmt.Errorf("group number %d is already bound to another group", legacyID)
		}
	}
	group.LegacyID = legacyID
	s.state.Groups[openID] = group
	if err := s.saveLocked(); err != nil {
		return Group{}, err
	}
	return cloneGroup(group), nil
}

// SetBotPermission 记录机器人在该群的身份（MEMBER / ADMINISTRATOR / OWNER）。
// StarBot 依赖该值判断能否 @全体成员。主要来源是 SyncGroupBotPermissions
// 每 10 分钟按官方 bot_state.member_role 自动校正；群管理员也可以用
// /设置机器人权限 手动改，但下一次校准会被 QQ 的真实身份覆盖。
func (s *Store) SetBotPermission(groupOpenID, permission string) (Group, error) {
	normalized := normalizePermission(permission)
	if normalized == "" {
		return Group{}, fmt.Errorf("permission must be MEMBER, ADMINISTRATOR, or OWNER")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.state.Groups[groupOpenID]
	if !ok {
		return Group{}, fmt.Errorf("group openid %q has not been observed", groupOpenID)
	}
	group.BotPermission = normalized
	s.state.Groups[groupOpenID] = group
	if err := s.saveLocked(); err != nil {
		return Group{}, err
	}
	return cloneGroup(group), nil
}

func (s *Store) RebindMember(groupOpenID, memberOpenID string, legacyID int64) (Member, error) {
	if legacyID <= 0 || legacyID >= dynamicIDFloor {
		return Member{}, fmt.Errorf("QQ number must be between 1 and %d", dynamicIDFloor-1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.state.Groups[groupOpenID]
	if !ok {
		return Member{}, fmt.Errorf("group openid %q has not been observed", groupOpenID)
	}
	member, ok := group.Members[memberOpenID]
	if !ok {
		return Member{}, fmt.Errorf("member openid %q has not been observed", memberOpenID)
	}
	if !member.Bound {
		return Member{}, fmt.Errorf("current member was not bound by chat command and cannot be changed here")
	}
	if member.LegacyID == legacyID {
		return member, nil
	}
	for candidateOpenID, candidate := range group.Members {
		if candidateOpenID != memberOpenID && candidate.Configured && candidate.LegacyID == legacyID {
			return Member{}, fmt.Errorf("QQ number %d is already bound to another member in this group", legacyID)
		}
	}
	if err := s.validateIdentityRebindingLocked(member.UnionOpenID); err != nil {
		return Member{}, err
	}
	oldLegacyID := member.LegacyID
	member.LegacyID = legacyID
	group.Members[memberOpenID] = member
	s.state.Groups[groupOpenID] = group
	s.propagateIdentityBindingLocked(member.UnionOpenID, legacyID)
	s.moveAdministratorLocked(oldLegacyID, legacyID)
	if err := s.saveLocked(); err != nil {
		return Member{}, err
	}
	return member, nil
}

func (s *Store) UnbindMember(groupOpenID, memberOpenID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.state.Groups[groupOpenID]
	if !ok {
		return 0, fmt.Errorf("group openid %q has not been observed", groupOpenID)
	}
	member, ok := group.Members[memberOpenID]
	if !ok || !member.Configured {
		return 0, fmt.Errorf("target member has not been bound")
	}
	if !member.Bound {
		return 0, fmt.Errorf("target mapping is configured statically and cannot be removed here")
	}
	if _, admin := s.state.Administrators[member.LegacyID]; admin {
		return 0, fmt.Errorf("global administrator must be removed from the administrator list first")
	}
	oldLegacyID := member.LegacyID
	unionOpenID := member.UnionOpenID
	delete(group.Members, memberOpenID)
	s.state.Groups[groupOpenID] = group
	if unionOpenID != "" && !s.configuredIdentityExistsLocked(unionOpenID) {
		delete(s.state.Identities, unionOpenID)
	}
	if err := s.saveLocked(); err != nil {
		return 0, err
	}
	return oldLegacyID, nil
}

func (s *Store) configuredIdentityExistsLocked(unionOpenID string) bool {
	for _, user := range s.state.Users {
		if user.UnionOpenID == unionOpenID && user.Configured {
			return true
		}
	}
	for _, group := range s.state.Groups {
		for _, member := range group.Members {
			if member.UnionOpenID == unionOpenID && member.Configured {
				return true
			}
		}
	}
	return false
}

func (s *Store) RebindUser(openID string, legacyID int64) (User, error) {
	if legacyID <= 0 || legacyID >= dynamicIDFloor {
		return User{}, fmt.Errorf("QQ number must be between 1 and %d", dynamicIDFloor-1)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.state.Users[openID]
	if !ok {
		return User{}, fmt.Errorf("user openid %q has not been observed", openID)
	}
	if !user.Bound {
		return User{}, fmt.Errorf("current user was not bound by chat command and cannot be changed here")
	}
	if user.LegacyID == legacyID {
		return user, nil
	}
	for candidateOpenID, candidate := range s.state.Users {
		if candidateOpenID != openID && candidate.Configured && candidate.LegacyID == legacyID {
			return User{}, fmt.Errorf("QQ number %d is already bound to another user", legacyID)
		}
	}
	if err := s.validateIdentityRebindingLocked(user.UnionOpenID); err != nil {
		return User{}, err
	}
	oldLegacyID := user.LegacyID
	user.LegacyID = legacyID
	s.state.Users[openID] = user
	s.propagateIdentityBindingLocked(user.UnionOpenID, legacyID)
	s.moveAdministratorLocked(oldLegacyID, legacyID)
	if err := s.saveLocked(); err != nil {
		return User{}, err
	}
	return user, nil
}

func (s *Store) validateIdentityBindingLocked(unionOpenID string, legacyID int64) error {
	if unionOpenID == "" {
		return nil
	}
	for _, user := range s.state.Users {
		if user.UnionOpenID == unionOpenID && user.Configured && user.LegacyID != legacyID {
			return fmt.Errorf("this identity is already bound to QQ number %d", user.LegacyID)
		}
	}
	for _, group := range s.state.Groups {
		for _, member := range group.Members {
			if member.UnionOpenID == unionOpenID && member.Configured && member.LegacyID != legacyID {
				return fmt.Errorf("this identity is already bound to QQ number %d", member.LegacyID)
			}
		}
	}
	return nil
}

func (s *Store) validateIdentityRebindingLocked(unionOpenID string) error {
	if unionOpenID == "" {
		return nil
	}
	for _, user := range s.state.Users {
		if user.UnionOpenID == unionOpenID && user.Configured && !user.Bound {
			return fmt.Errorf("this identity is configured by an administrator and cannot be changed here")
		}
	}
	for _, group := range s.state.Groups {
		for _, member := range group.Members {
			if member.UnionOpenID == unionOpenID && member.Configured && !member.Bound {
				return fmt.Errorf("this identity is configured by an administrator and cannot be changed here")
			}
		}
	}
	return nil
}

func (s *Store) propagateIdentityBindingLocked(unionOpenID string, legacyID int64) {
	if unionOpenID == "" {
		return
	}
	s.state.Identities[unionOpenID] = legacyID
	for openID, user := range s.state.Users {
		if user.UnionOpenID == unionOpenID {
			user.LegacyID = legacyID
			user.Configured = true
			user.Bound = true
			s.state.Users[openID] = user
		}
	}
	for groupOpenID, group := range s.state.Groups {
		for memberOpenID, member := range group.Members {
			if member.UnionOpenID == unionOpenID {
				member.LegacyID = legacyID
				member.Configured = true
				member.Bound = true
				group.Members[memberOpenID] = member
			}
		}
		s.state.Groups[groupOpenID] = group
	}
}

func (s *Store) GroupByLegacy(id int64) (Group, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var fallback Group
	found := false
	for _, group := range s.state.Groups {
		if group.LegacyID == id {
			if group.Configured {
				return cloneGroup(group), true
			}
			fallback = group
			found = true
		}
	}
	return cloneGroup(fallback), found
}

func (s *Store) GroupByOpenID(openID string) (Group, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	group, ok := s.state.Groups[openID]
	return cloneGroup(group), ok
}

func (s *Store) MemberByLegacy(groupLegacyID, memberLegacyID int64) (Member, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var fallback Member
	found := false
	for _, group := range s.state.Groups {
		if group.LegacyID != groupLegacyID {
			continue
		}
		for _, member := range group.Members {
			if member.LegacyID == memberLegacyID {
				if member.Configured {
					return member, true
				}
				fallback = member
				found = true
			}
		}
	}
	return fallback, found
}

func (s *Store) MemberByOpenID(groupOpenID, memberOpenID string) (Member, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	group, ok := s.state.Groups[groupOpenID]
	if !ok {
		return Member{}, false
	}
	member, ok := group.Members[memberOpenID]
	return member, ok
}

func (s *Store) UserByLegacy(id int64) (User, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var fallback User
	found := false
	for _, user := range s.state.Users {
		if user.LegacyID == id {
			if user.Configured {
				return user, true
			}
			fallback = user
			found = true
		}
	}
	return fallback, found
}

func (s *Store) ConfiguredGroups() []Group {
	return s.Groups(false)
}

func (s *Store) Groups(includeObserved bool) []Group {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Group, 0, len(s.state.Groups))
	for _, group := range s.state.Groups {
		if includeObserved || group.Configured {
			result = append(result, cloneGroup(group))
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].LegacyID < result[j].LegacyID })
	return result
}

func (s *Store) ConfiguredUsers() []User {
	return s.Users(false)
}

func (s *Store) Users(includeObserved bool) []User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]User, 0, len(s.state.Users))
	for _, user := range s.state.Users {
		if includeObserved || user.Configured {
			result = append(result, user)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].LegacyID < result[j].LegacyID })
	return result
}

func (s *Store) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := Snapshot{Version: s.state.Version}
	for _, group := range s.state.Groups {
		result.Groups = append(result.Groups, cloneGroup(group))
	}
	for _, user := range s.state.Users {
		result.Users = append(result.Users, user)
	}
	for _, admin := range s.state.Administrators {
		result.Administrators = append(result.Administrators, admin)
	}
	sort.Slice(result.Groups, func(i, j int) bool { return result.Groups[i].LegacyID < result.Groups[j].LegacyID })
	sort.Slice(result.Users, func(i, j int) bool { return result.Users[i].LegacyID < result.Users[j].LegacyID })
	sort.Slice(result.Administrators, func(i, j int) bool { return result.Administrators[i].LegacyID < result.Administrators[j].LegacyID })
	return result
}

func (s *Store) moveAdministratorLocked(oldLegacyID, newLegacyID int64) {
	if oldLegacyID == newLegacyID {
		return
	}
	admin, ok := s.state.Administrators[oldLegacyID]
	if !ok {
		return
	}
	delete(s.state.Administrators, oldLegacyID)
	admin.LegacyID = newLegacyID
	s.state.Administrators[newLegacyID] = admin
}

func (s *Store) dynamicIDLocked(namespace, openID string, used func(int64) bool) int64 {
	for salt := 0; ; salt++ {
		h := fnv.New64a()
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d", namespace, openID, salt)
		candidate := dynamicIDFloor + int64(h.Sum64()%uint64(dynamicIDRange))
		if !used(candidate) {
			return candidate
		}
	}
}

func (s *Store) groupIDUsedLocked(id int64) bool {
	for _, group := range s.state.Groups {
		if group.LegacyID == id {
			return true
		}
	}
	return false
}

func (s *Store) userIDUsedLocked(id int64) bool {
	for _, user := range s.state.Users {
		if user.LegacyID == id {
			return true
		}
	}
	return false
}

func (s *Store) identityIDUsedLocked(id int64) bool {
	if s.userIDUsedLocked(id) {
		return true
	}
	for _, group := range s.state.Groups {
		for _, member := range group.Members {
			if member.LegacyID == id {
				return true
			}
		}
	}
	return false
}

func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal mapping state: %w", err)
	}
	if err := s.persistence.Save(append(data, '\n')); err != nil {
		return fmt.Errorf("write mapping state: %w", err)
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil || s.persistence == nil {
		return nil
	}
	return s.persistence.Close()
}

func cloneGroup(group Group) Group {
	clone := group
	clone.Members = make(map[string]Member, len(group.Members))
	for key, member := range group.Members {
		clone.Members[key] = member
	}
	return clone
}

func normalizePermission(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "ADMIN", "ADMINISTRATOR":
		return "ADMINISTRATOR"
	case "OWNER":
		return "OWNER"
	default:
		return "MEMBER"
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
