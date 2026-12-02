package blindbox

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg := defaults()
	cfg.Mirai.BaseURL = "http://127.0.0.1:7830"
	cfg.Mirai.Account = 900001
	cfg.Blindbox.StateFile = filepath.Join(t.TempDir(), "state.json")
	cfg.Blindbox.DailyLimitPerUser = 2
	cfg.Blindbox.CooldownSeconds = 30
	return cfg
}

func TestMatchCommandAcceptsBareAndPrefixedForms(t *testing.T) {
	cfg := testConfig(t).Blindbox
	for _, text := range []string{"禁言盲盒", "/禁言盲盒", "  /禁言盲盒  ", "禁言盲盒\u3000"} {
		if !MatchCommand(cfg, text) {
			t.Fatalf("expected %q to match", text)
		}
	}
	for _, text := range []string{"", "禁言", "/禁言盲盒 2", "盲盒"} {
		if MatchCommand(cfg, text) {
			t.Fatalf("expected %q not to match", text)
		}
	}
}

func TestStripMentionsRemovesAtTokens(t *testing.T) {
	if got := StripMentions("<@ABC123> 禁言盲盒"); strings.TrimSpace(got) != "禁言盲盒" {
		t.Fatalf("unexpected stripped text: %q", got)
	}
	if got := StripMentions("没有 at 的文本"); got != "没有 at 的文本" {
		t.Fatalf("plain text should pass through, got %q", got)
	}
}

func TestFormatDuration(t *testing.T) {
	cases := map[int]string{
		30:      "30 秒",
		87:      "1 分 27 秒",
		600:     "10 分钟",
		3600:    "1 小时",
		12090:   "3 小时 21 分",
		86400:   "1 天",
		2246400: "26 天",
	}
	for seconds, want := range cases {
		if got := FormatDuration(seconds); got != want {
			t.Fatalf("FormatDuration(%d) = %q, want %q", seconds, got, want)
		}
	}
}

func TestRollStaysInsideConfiguredRange(t *testing.T) {
	box, err := NewBox(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg := box.cfg.Blindbox.Duration
	for i := 0; i < 2000; i++ {
		seconds := box.RollSeconds()
		if seconds < cfg.MinSeconds || seconds > cfg.MaxSeconds {
			t.Fatalf("roll out of range: %d", seconds)
		}
	}
}

// 模型核心断言：α=1.57、下限 30 秒时，[20 天, 30 天] 必须落在 0.04%，
// 整体期望约 87 分钟。改 α 而没重算的话，这里会先炸。
func TestPowerLawMatchesDesignTargets(t *testing.T) {
	box, err := NewBox(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	jackpot := box.BandProbability(20*86400, 30*86400)
	if math.Abs(jackpot-0.0004) > 5e-5 {
		t.Fatalf("P(20d~30d) = %.6f, want ≈0.0004", jackpot)
	}
	expected := box.ExpectedSeconds()
	if math.Abs(expected-5244)/5244 > 0.02 {
		t.Fatalf("expected duration = %.0fs (%.1fmin), want ≈5244s (87min)", expected, expected/60)
	}
}

func TestRollDistributionSample(t *testing.T) {
	box, err := NewBox(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	const n = 400000
	inJackpot := 0
	withinMinute := 0
	for i := 0; i < n; i++ {
		seconds := box.RollSeconds()
		if seconds >= 20*86400 {
			inJackpot++
		}
		if seconds <= 60 {
			withinMinute++
		}
	}
	rate := float64(inJackpot) / n
	if rate < 0.0002 || rate > 0.0007 {
		t.Fatalf("sampled jackpot rate = %.5f, want ≈0.0004", rate)
	}
	minuteRate := float64(withinMinute) / n
	if minuteRate < 0.25 || minuteRate > 0.42 {
		t.Fatalf("sampled <=1min rate = %.3f, want ≈0.33", minuteRate)
	}
}

func TestDailyLimitAndCooldown(t *testing.T) {
	cfg := testConfig(t)
	box, err := NewBox(cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 15, 20, 0, 0, 0, time.Local)
	box.now = func() time.Time { return now }

	if ok, reason, remaining := box.Check(100, 200); !ok {
		t.Fatalf("first attempt should pass: %s", reason)
	} else if remaining != 2 {
		t.Fatalf("unexpected remaining: %d", remaining)
	}
	if err := box.Commit(100, 200); err != nil {
		t.Fatal(err)
	}

	if ok, reason, _ := box.Check(100, 200); ok {
		t.Fatalf("cooldown should block, got %q", reason)
	}
	now = now.Add(31 * time.Second)
	if ok, reason, _ := box.Check(100, 200); !ok {
		t.Fatalf("after cooldown should pass: %s", reason)
	}
	if err := box.Commit(100, 200); err != nil {
		t.Fatal(err)
	}

	now = now.Add(31 * time.Second)
	if ok, reason, _ := box.Check(100, 200); ok {
		t.Fatalf("daily limit should block, got %q", reason)
	}
	if ok, reason, _ := box.Check(100, 201); !ok {
		t.Fatalf("another member should not be limited: %s", reason)
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	cfg := testConfig(t)
	now := time.Date(2026, 11, 15, 20, 0, 0, 0, time.Local)
	clock := func() time.Time { return now }
	box, err := newBox(cfg, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := box.Commit(100, 200); err != nil {
		t.Fatal(err)
	}

	// 用同一个注入时钟重载，避免依赖真实日期导致跨天失败。
	reloaded, err := newBox(cfg, clock)
	if err != nil {
		t.Fatal(err)
	}
	ok, reason, remaining := reloaded.Check(100, 200)
	if ok {
		t.Fatalf("restart lost the cooldown state")
	}
	if !strings.Contains(reason, "秒后再开") {
		t.Fatalf("unexpected cooldown reason: %q", reason)
	}
	if remaining != 1 {
		t.Fatalf("unexpected remaining after restart: %d", remaining)
	}
}

func TestRenderFillsPlaceholders(t *testing.T) {
	cfg := testConfig(t)
	cfg.Blindbox.Replies = []string{"{name} 抽中 {duration}（{minutes} 分 / {seconds} 秒）"}
	box, err := NewBox(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := box.Render("小飞", 1080); got != "小飞 抽中 18 分钟（18 分 / 1080 秒）" {
		t.Fatalf("unexpected render: %q", got)
	}
}
