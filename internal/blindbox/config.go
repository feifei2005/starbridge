package blindbox

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 是盲盒服务的最小配置。默认值面向"自虐盲盒"：自己发命令、自己中招。
type Config struct {
	Mirai    MiraiConfig    `yaml:"mirai"`
	Blindbox BlindboxConfig `yaml:"blindbox"`
}

type MiraiConfig struct {
	BaseURL   string `yaml:"base_url"`
	Account   int64  `yaml:"account"`
	VerifyKey string `yaml:"verify_key"`
}

// DurationConfig 描述禁言时长的概率模型：幂律（Pareto）分布。
//
//	f(x) ∝ x^(-alpha),  x ∈ [min_seconds, max_seconds]
//
// alpha=1 时退化成对数均匀（每个数量级概率相同）；alpha 越大，概率越向短时长集中，
// 长尾越稀有。用它就能同时钉死"某个区间占总概率多少"和整体期望。
type DurationConfig struct {
	Alpha float64 `yaml:"alpha"`
	// MinSeconds 是最短禁言，官方最小粒度是秒。
	MinSeconds int `yaml:"min_seconds"`
	// MaxSeconds 是最长禁言，官方上限 30 天。
	MaxSeconds int `yaml:"max_seconds"`
}

const (
	// MaxMuteSeconds 是官方单次禁言上限（30 天）。
	MaxMuteSeconds = 30 * 24 * 60 * 60
)

type BlindboxConfig struct {
	// Command 是不带前缀的命令词，例如 禁言盲盒。
	Command string `yaml:"command"`
	// CommandPrefix 允许 "/禁言盲盒"。留空表示只认裸命令。
	CommandPrefix string `yaml:"command_prefix"`
	// RequireAt 为 true 时必须 @ 机器人。群设置成"仅@机器人"时它其实是必要项。
	RequireAt bool `yaml:"require_at"`
	// DailyLimitPerUser 每人每天可开的次数，0 表示不限。
	DailyLimitPerUser int `yaml:"daily_limit_per_user"`
	// CooldownSeconds 是同一人两次开盒之间的最短间隔。
	CooldownSeconds int `yaml:"cooldown_seconds"`
	// StateFile 记录当日次数，重启不丢。
	StateFile string `yaml:"state_file"`
	// Duration 是时长分布参数。
	Duration DurationConfig `yaml:"duration"`
	// Replies 是命中后的播报文案，可用 {name} {duration} {minutes} {seconds} 占位。
	Replies []string `yaml:"replies"`
	// FailureReplies 是禁言失败时的兜底文案，占位 {reason}。
	FailureReplies []string `yaml:"failure_replies"`
}

func defaults() Config {
	return Config{
		Mirai: MiraiConfig{
			BaseURL:   "http://127.0.0.1:7830",
			VerifyKey: "StarBot",
		},
		Blindbox: BlindboxConfig{
			Command:           "禁言盲盒",
			CommandPrefix:     "/",
			RequireAt:         true,
			DailyLimitPerUser: 0,
			CooldownSeconds:   60,
			StateFile:         "data/blindbox-state.json",
			Duration: DurationConfig{
				// α=1.57 配合 30 秒下限：[20 天, 30 天] 占总概率 0.04%，整体期望约 87 分钟。
				// 改 α 会同时改变这两个值，改完看启动日志里的自检输出。
				Alpha:      1.57,
				MinSeconds: 30,
				MaxSeconds: MaxMuteSeconds,
			},
			Replies: []string{
				"恭喜 {name} 抽中了 {duration} 禁言套餐！",
				"{name} 手气不错，开出 {duration} 静音大礼包。",
				"盲盒开启：{name} 获得 {duration} 禁言体验卡。",
				"{name} 这一发开出了 {duration}，属实欧气。",
			},
			FailureReplies: []string{
				"盲盒开不动：{reason}",
			},
		},
	}
}

func Load(path string) (Config, error) {
	cfg := defaults()
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	data = []byte(os.ExpandEnv(string(data)))
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	var problems []string
	if strings.TrimSpace(c.Mirai.BaseURL) == "" {
		problems = append(problems, "mirai.base_url is required")
	}
	if c.Mirai.Account <= 0 {
		problems = append(problems, "mirai.account must be the same positive alias used by StarBridge")
	}
	if strings.TrimSpace(c.Mirai.VerifyKey) == "" {
		problems = append(problems, "mirai.verify_key is required")
	}
	if strings.TrimSpace(c.Blindbox.Command) == "" {
		problems = append(problems, "blindbox.command is required")
	}
	if c.Blindbox.Duration.Alpha <= 0 {
		problems = append(problems, "blindbox.duration.alpha must be positive")
	}
	if c.Blindbox.Duration.MinSeconds < 1 {
		problems = append(problems, "blindbox.duration.min_seconds must be at least 1")
	}
	if c.Blindbox.Duration.MaxSeconds <= c.Blindbox.Duration.MinSeconds {
		problems = append(problems, "blindbox.duration.max_seconds must be greater than min_seconds")
	}
	if c.Blindbox.Duration.MaxSeconds > MaxMuteSeconds {
		problems = append(problems, "blindbox.duration.max_seconds must not exceed 30 days (official limit)")
	}
	if c.Blindbox.DailyLimitPerUser < 0 {
		problems = append(problems, "blindbox.daily_limit_per_user must not be negative")
	}
	if c.Blindbox.CooldownSeconds < 0 {
		problems = append(problems, "blindbox.cooldown_seconds must not be negative")
	}
	if strings.TrimSpace(c.Blindbox.StateFile) == "" {
		problems = append(problems, "blindbox.state_file is required")
	}
	if len(c.Blindbox.Replies) == 0 {
		problems = append(problems, "blindbox.replies must have at least one template")
	}
	if len(problems) != 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}
