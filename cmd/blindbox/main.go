// Command blindbox 是"禁言盲盒"小服务：作为 StarBridge 的一个 Mirai 客户端，
// 收到开盒命令后抽一个随机时长，把发送者自己禁言，并播报结果。
//
// 它刻意不做协议适配、不碰 QQ 官方 API，只通过 StarBridge 暴露的 mirai-api-http
// 接口工作，因此可以随时启停、崩溃也不影响主链路。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"starbridge/internal/blindbox"
)

type client struct {
	cfg     blindbox.Config
	box     *blindbox.Box
	http    *http.Client
	log     *slog.Logger
	session string
}

func main() {
	configPath := flag.String("config", "config.yaml", "path to the blindbox YAML configuration")
	flag.Parse()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := blindbox.Load(*configPath)
	if err != nil {
		logger.Error("加载配置失败", "error", err)
		os.Exit(1)
	}
	box, err := blindbox.NewBox(cfg)
	if err != nil {
		logger.Error("初始化盲盒状态失败", "error", err)
		os.Exit(1)
	}
	c := &client{cfg: cfg, box: box, http: &http.Client{Timeout: 20 * time.Second}, log: logger}

	// 启动自检：把概率模型的几个关键数字打出来，方便改完参数后核对。
	logger.Info("时长模型已加载",
		"alpha", cfg.Blindbox.Duration.Alpha,
		"min", blindbox.FormatDuration(cfg.Blindbox.Duration.MinSeconds),
		"max", blindbox.FormatDuration(cfg.Blindbox.Duration.MaxSeconds),
		"expected", blindbox.FormatDuration(int(box.ExpectedSeconds())),
		"p_within_1min", fmt.Sprintf("%.1f%%", box.BandProbability(0, 60)*100),
		"p_within_1h", fmt.Sprintf("%.1f%%", box.BandProbability(0, 3600)*100),
		"p_20d_30d", fmt.Sprintf("%.4f%%", box.BandProbability(20*86400, 30*86400)*100),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := c.run(ctx); err != nil && !errors.Is(err, errStopped) {
		logger.Error("盲盒服务已停止", "error", err)
		os.Exit(1)
	}
}

var errStopped = errors.New("stopped")

// --- Mirai 协议的数据结构（只取用到的字段）---

type wsFrame struct {
	SyncID string          `json:"syncId"`
	Data   json.RawMessage `json:"data"`
}

type chainElement struct {
	Type   string `json:"type"`
	Text   string `json:"text"`
	Target int64  `json:"target"`
	ID     int64  `json:"id"`
}

type groupMessage struct {
	Type         string         `json:"type"`
	MessageChain []chainElement `json:"messageChain"`
	Sender       struct {
		ID         int64  `json:"id"`
		MemberName string `json:"memberName"`
		Group      struct {
			ID int64 `json:"id"`
		} `json:"group"`
	} `json:"sender"`
}

func (c *client) run(ctx context.Context) error {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return errStopped
		}
		err := c.loop(ctx)
		if ctx.Err() != nil {
			return errStopped
		}
		c.log.Warn("与 StarBridge 的连接中断，准备重连", "error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return errStopped
		case <-time.After(backoff):
		}
		if backoff < 15*time.Second {
			backoff *= 2
		}
	}
}

func (c *client) loop(ctx context.Context) error {
	if err := c.verify(); err != nil {
		return err
	}
	wsURL := strings.Replace(c.cfg.Mirai.BaseURL, "http://", "ws://", 1)
	wsURL = strings.Replace(wsURL, "https://", "wss://", 1)
	wsURL = strings.TrimRight(wsURL, "/") + "/all?qq=" + url.QueryEscape(fmt.Sprint(c.cfg.Mirai.Account)) +
		"&verifyKey=" + url.QueryEscape(c.cfg.Mirai.VerifyKey)

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		return fmt.Errorf("连接 mirai websocket: %w", err)
	}
	defer conn.Close()
	c.log.Info("已连接到 StarBridge", "url", c.cfg.Mirai.BaseURL, "account", c.cfg.Mirai.Account)

	for {
		var frame wsFrame
		if err := conn.ReadJSON(&frame); err != nil {
			return err
		}
		if len(frame.Data) == 0 || frame.Data[0] != '{' {
			continue
		}
		var event groupMessage
		if err := json.Unmarshal(frame.Data, &event); err != nil || event.Type != "GroupMessage" {
			continue
		}
		c.handle(event)
	}
}

func (c *client) verify() error {
	var result struct {
		Code    int    `json:"code"`
		Session string `json:"session"`
		Message string `json:"msg"`
	}
	if err := c.post("/verify", map[string]any{"verifyKey": c.cfg.Mirai.VerifyKey}, &result); err != nil {
		return err
	}
	if result.Code != 0 || result.Session == "" {
		return fmt.Errorf("verify 失败: code=%d msg=%s", result.Code, result.Message)
	}
	c.session = result.Session
	return nil
}

func (c *client) handle(event groupMessage) {
	groupID := event.Sender.Group.ID
	memberID := event.Sender.ID
	if groupID <= 0 || memberID <= 0 {
		return
	}
	var text strings.Builder
	var sourceID int64
	atBot := false
	for _, element := range event.MessageChain {
		switch element.Type {
		case "Plain":
			text.WriteString(element.Text)
		case "At":
			if element.Target == c.cfg.Mirai.Account {
				atBot = true
			}
		case "Source":
			sourceID = element.ID
		}
	}
	if c.cfg.Blindbox.RequireAt && !atBot {
		return
	}
	plain := blindbox.StripMentions(text.String())
	if !blindbox.MatchCommand(c.cfg.Blindbox, plain) {
		return
	}
	if !blindbox.MatchCommand(c.cfg.Blindbox, plain) {
		return
	}

	name := event.Sender.MemberName
	if name == "" {
		name = fmt.Sprint(memberID)
	}
	ok, reason, _ := c.box.Check(groupID, memberID)
	if !ok {
		c.reply(groupID, sourceID, reason)
		return
	}

	seconds := c.box.RollSeconds()
	if err := c.mute(groupID, memberID, seconds); err != nil {
		c.log.Warn("禁言失败", "group", groupID, "member", memberID, "error", err)
		c.reply(groupID, sourceID, c.box.RenderFailure(muteFailureReason(err)))
		return
	}
	if err := c.box.Commit(groupID, memberID); err != nil {
		c.log.Error("记录盲盒次数失败", "error", err)
	}
	c.log.Info("盲盒已开", "group", groupID, "member", memberID, "name", name,
		"seconds", seconds, "duration", blindbox.FormatDuration(seconds))
	c.reply(groupID, sourceID, c.box.Render(name, seconds))
}

func muteFailureReason(err error) string {
	var remote *remoteError
	if errors.As(err, &remote) {
		switch remote.Code {
		case 10:
			return "管理员或群主不会被禁言，换个号再来"
		case 5:
			return "机器人还不认识你，先发条消息让它看到你（或让管理员补一次绑定）"
		}
		if remote.Message != "" {
			return remote.Message
		}
	}
	return "QQ 那边拒绝了这次禁言"
}

type remoteError struct {
	Code    int
	Message string
}

func (e *remoteError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("mirai 返回 code=%d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("mirai 返回 code=%d", e.Code)
}

func (c *client) mute(groupID, memberID int64, seconds int) error {
	var result struct {
		Code    int    `json:"code"`
		Message string `json:"msg"`
	}
	if err := c.post("/mute", map[string]any{
		"sessionKey": c.session,
		"target":     groupID,
		"memberId":   memberID,
		"time":       seconds,
	}, &result); err != nil {
		return err
	}
	if result.Code != 0 {
		return &remoteError{Code: result.Code, Message: result.Message}
	}
	return nil
}

func (c *client) reply(groupID int64, quote int64, text string) {
	payload := map[string]any{
		"sessionKey":   c.session,
		"target":       groupID,
		"messageChain": []any{map[string]any{"type": "Plain", "text": text}},
	}
	if quote > 0 {
		payload["quote"] = quote
	}
	var result struct {
		Code    int    `json:"code"`
		Message string `json:"msg"`
	}
	if err := c.post("/sendGroupMessage", payload, &result); err != nil {
		c.log.Error("发送播报失败", "group", groupID, "error", err)
		return
	}
	if result.Code != 0 {
		c.log.Error("发送播报失败", "group", groupID, "code", result.Code, "msg", result.Message)
	}
}

func (c *client) post(path string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(c.cfg.Mirai.BaseURL, "/") + path
	resp, err := c.http.Post(endpoint, "application/json; charset=utf-8", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s: http=%d body=%s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return json.Unmarshal(data, out)
}
