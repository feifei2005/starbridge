package blindbox

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// State 是跨重启保留的当日额度与冷却记录。
type State struct {
	Date   string           `json:"date"`
	Counts map[string]int   `json:"counts"`
	LastAt map[string]int64 `json:"last_at"`
}

// Box 负责"能不能开、开多久、说什么"这三件纯业务，不做任何网络调用。
type Box struct {
	cfg Config

	mu    sync.Mutex
	state State
	rng   *rand.Rand

	// now 可注入，方便测试。
	now func() time.Time
}

func NewBox(cfg Config) (*Box, error) {
	return newBox(cfg, time.Now)
}

// newBox 允许注入时钟。load() 会用它判断"记录是否属于今天"，
// 所以时钟必须在 load 之前就位，否则跨天重载会把状态清空。
func newBox(cfg Config, now func() time.Time) (*Box, error) {
	box := &Box{
		cfg:   cfg,
		rng:   rand.New(rand.NewSource(time.Now().UnixNano())),
		now:   now,
		state: State{Counts: map[string]int{}, LastAt: map[string]int64{}},
	}
	if err := box.load(); err != nil {
		return nil, err
	}
	return box, nil
}

func (b *Box) load() error {
	data, err := os.ReadFile(b.cfg.Blindbox.StateFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read blindbox state: %w", err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("parse blindbox state: %w", err)
	}
	if state.Counts == nil {
		state.Counts = map[string]int{}
	}
	if state.LastAt == nil {
		state.LastAt = map[string]int64{}
	}
	b.state = state
	if b.state.Date != b.today() {
		b.resetLocked()
	}
	return nil
}

func (b *Box) today() string {
	return b.now().Format("2006-01-02")
}

func (b *Box) resetLocked() {
	b.state.Date = b.today()
	b.state.Counts = map[string]int{}
	b.state.LastAt = map[string]int64{}
}

func (b *Box) saveLocked() error {
	if dir := filepath.Dir(b.cfg.Blindbox.StateFile); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(b.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.cfg.Blindbox.StateFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.cfg.Blindbox.StateFile)
}

func limitKey(groupID, memberID int64) string {
	return strconv.FormatInt(groupID, 10) + ":" + strconv.FormatInt(memberID, 10)
}

// Check 判断这个人现在能不能开盒，顺带把今天剩余次数带出来。
func (b *Box) Check(groupID, memberID int64) (bool, string, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.Date != b.today() {
		b.resetLocked()
	}
	key := limitKey(groupID, memberID)
	used := b.state.Counts[key]
	remaining := -1
	if b.cfg.Blindbox.DailyLimitPerUser > 0 {
		if used >= b.cfg.Blindbox.DailyLimitPerUser {
			return false, fmt.Sprintf("今天的 %d 次盲盒已经开完了，明天再来", b.cfg.Blindbox.DailyLimitPerUser), 0
		}
		remaining = b.cfg.Blindbox.DailyLimitPerUser - used
	}
	if cooldown := b.cfg.Blindbox.CooldownSeconds; cooldown > 0 {
		if last, ok := b.state.LastAt[key]; ok {
			if wait := int64(cooldown) - (b.now().Unix() - last); wait > 0 {
				return false, fmt.Sprintf("手速太快了，%d 秒后再开", wait), remaining
			}
		}
	}
	return true, "", remaining
}

// RollSeconds 按幂律分布抽一个禁言时长（秒）。
//
// 用逆变换采样：F(x) = (a^(1-α) - x^(1-α)) / (a^(1-α) - b^(1-α))，
// 反解得 x = [a^(1-α) - u·(a^(1-α) - b^(1-α))]^(1/(1-α))。
// α=1 时退化成对数均匀：x = a·(b/a)^u。
func (b *Box) RollSeconds() int {
	b.mu.Lock()
	u := b.rng.Float64()
	b.mu.Unlock()
	return b.durationAt(u)
}

func (b *Box) durationAt(u float64) int {
	cfg := b.cfg.Blindbox.Duration
	a := float64(cfg.MinSeconds)
	limit := float64(cfg.MaxSeconds)
	alpha := cfg.Alpha

	var x float64
	if math.Abs(alpha-1) < 1e-9 {
		x = a * math.Pow(limit/a, u)
	} else {
		head := math.Pow(a, 1-alpha)
		tail := math.Pow(limit, 1-alpha)
		x = math.Pow(head-u*(head-tail), 1/(1-alpha))
	}

	seconds := int(math.Round(x))
	if seconds < cfg.MinSeconds {
		seconds = cfg.MinSeconds
	}
	if seconds > cfg.MaxSeconds {
		seconds = cfg.MaxSeconds
	}
	return seconds
}

// FormatDuration 把秒数写成人话：87 秒 / 12 分钟 / 3 小时 20 分 / 26 天。
func FormatDuration(seconds int) string {
	switch {
	case seconds < 60:
		return fmt.Sprintf("%d 秒", seconds)
	case seconds < 3600:
		minutes, rest := seconds/60, seconds%60
		if rest == 0 {
			return fmt.Sprintf("%d 分钟", minutes)
		}
		return fmt.Sprintf("%d 分 %d 秒", minutes, rest)
	case seconds < 86400:
		hours, rest := seconds/3600, (seconds%3600)/60
		if rest == 0 {
			return fmt.Sprintf("%d 小时", hours)
		}
		return fmt.Sprintf("%d 小时 %d 分", hours, rest)
	default:
		days, rest := seconds/86400, (seconds%86400)/3600
		if rest == 0 {
			return fmt.Sprintf("%d 天", days)
		}
		return fmt.Sprintf("%d 天 %d 小时", days, rest)
	}
}

// Commit 记录一次成功开盒。
func (b *Box) Commit(groupID, memberID int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.Date != b.today() {
		b.resetLocked()
	}
	key := limitKey(groupID, memberID)
	b.state.Counts[key]++
	b.state.LastAt[key] = b.now().Unix()
	return b.saveLocked()
}

// Render 用模板生成播报文案。
func (b *Box) Render(name string, seconds int) string {
	template := b.cfg.Blindbox.Replies[b.pickLocked(len(b.cfg.Blindbox.Replies))]
	return strings.NewReplacer(
		"{name}", name,
		"{duration}", FormatDuration(seconds),
		"{minutes}", strconv.Itoa(seconds/60),
		"{seconds}", strconv.Itoa(seconds),
	).Replace(template)
}

// RenderFailure 生成失败文案。
func (b *Box) RenderFailure(reason string) string {
	templates := b.cfg.Blindbox.FailureReplies
	if len(templates) == 0 {
		return reason
	}
	return strings.NewReplacer("{reason}", reason).Replace(templates[b.pickLocked(len(templates))])
}

func (b *Box) pickLocked(n int) int {
	if n <= 1 {
		return 0
	}
	return b.rng.Intn(n)
}

// MatchCommand 判断纯文本是不是开盒命令。@ 片段必须由调用方先剥掉。
func MatchCommand(cfg BlindboxConfig, text string) bool {
	normalized := strings.TrimSpace(strings.ReplaceAll(text, "\u3000", " "))
	normalized = strings.TrimSpace(normalized)
	if normalized == "" {
		return false
	}
	if normalized == cfg.Command {
		return true
	}
	if prefix := cfg.CommandPrefix; prefix != "" {
		return normalized == prefix+cfg.Command
	}
	return false
}

// StripMentions 去掉 `<@openid>` 这类 @ 片段，只留下可读文本。
func StripMentions(text string) string {
	var b strings.Builder
	for {
		start := strings.Index(text, "<@")
		if start < 0 {
			b.WriteString(text)
			break
		}
		b.WriteString(text[:start])
		end := strings.IndexByte(text[start:], '>')
		if end < 0 {
			break
		}
		text = text[start+end+1:]
	}
	return b.String()
}

// BandProbability 返回落在 [lo, hi] 秒区间的理论概率。
func (b *Box) BandProbability(lo, hi int) float64 {
	return b.cdf(float64(hi)) - b.cdf(float64(lo))
}

// ExpectedSeconds 返回理论期望（秒）。α=1 或 α=2 时用采样兜底。
func (b *Box) ExpectedSeconds() float64 {
	cfg := b.cfg.Blindbox.Duration
	alpha := cfg.Alpha
	if math.Abs(alpha-1) < 1e-9 || math.Abs(alpha-2) < 1e-9 {
		return b.sampleMean(200000)
	}
	a := math.Pow(float64(cfg.MinSeconds), 2-alpha)
	limit := math.Pow(float64(cfg.MaxSeconds), 2-alpha)
	head := math.Pow(float64(cfg.MinSeconds), 1-alpha)
	tail := math.Pow(float64(cfg.MaxSeconds), 1-alpha)
	return ((limit - a) / (2 - alpha)) / ((head - tail) / (alpha - 1))
}

func (b *Box) cdf(x float64) float64 {
	cfg := b.cfg.Blindbox.Duration
	a := float64(cfg.MinSeconds)
	limit := float64(cfg.MaxSeconds)
	if x <= a {
		return 0
	}
	if x >= limit {
		return 1
	}
	alpha := cfg.Alpha
	if math.Abs(alpha-1) < 1e-9 {
		return math.Log(x/a) / math.Log(limit/a)
	}
	head := math.Pow(a, 1-alpha)
	tail := math.Pow(limit, 1-alpha)
	return (head - math.Pow(x, 1-alpha)) / (head - tail)
}

func (b *Box) sampleMean(n int) float64 {
	total := 0.0
	for i := 0; i < n; i++ {
		total += float64(b.durationAt(b.rng.Float64()))
	}
	return total / float64(n)
}
