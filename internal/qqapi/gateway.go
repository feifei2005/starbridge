package qqapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opResume         = 6
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatACK   = 11
)

type GatewayHandler func(context.Context, GatewayPayload) error

type Gateway struct {
	client *Client
	log    *slog.Logger

	connected atomic.Bool
	bot       atomic.Value

	sessionMu sync.Mutex
	sessionID string
	lastSeq   int64
	hasSeq    bool
}

func NewGateway(client *Client, logger *slog.Logger) *Gateway {
	if logger == nil {
		logger = slog.Default()
	}
	return &Gateway{client: client, log: logger}
}

func (g *Gateway) Connected() bool {
	return g.connected.Load()
}

func (g *Gateway) Bot() (BotUser, bool) {
	value := g.bot.Load()
	if value == nil {
		return BotUser{}, false
	}
	return value.(BotUser), true
}

func (g *Gateway) Run(ctx context.Context, handler GatewayHandler) error {
	backoff := time.Second
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := g.runOnce(ctx, handler)
		g.connected.Store(false)
		if err == nil || errors.Is(err, context.Canceled) {
			return err
		}
		var closeErr *websocket.CloseError
		if errors.As(err, &closeErr) && (closeErr.Code == 4914 || closeErr.Code == 4915) {
			return fmt.Errorf("qq gateway rejected bot permanently (code=%d): %w", closeErr.Code, err)
		}
		g.log.Warn("QQ Gateway 连接中断，准备重连", "error", err, "backoff", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

func (g *Gateway) runOnce(ctx context.Context, handler GatewayHandler) error {
	endpoint, err := g.client.Gateway(ctx)
	if err != nil {
		return fmt.Errorf("get qq gateway endpoint: %w", err)
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, endpoint, http.Header{"User-Agent": []string{"StarBridge/0.1"}})
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial qq gateway (http=%d): %w", resp.StatusCode, err)
		}
		return fmt.Errorf("dial qq gateway: %w", err)
	}
	defer conn.Close()
	conn.SetReadLimit(8 << 20)

	var hello GatewayPayload
	if err := conn.ReadJSON(&hello); err != nil {
		return fmt.Errorf("read qq gateway hello: %w", err)
	}
	if hello.Op != opHello {
		return fmt.Errorf("qq gateway first opcode was %d, expected hello", hello.Op)
	}
	var helloData struct {
		HeartbeatInterval int `json:"heartbeat_interval"`
	}
	if err := json.Unmarshal(hello.D, &helloData); err != nil || helloData.HeartbeatInterval <= 0 {
		return fmt.Errorf("decode qq gateway hello: %w", err)
	}
	heartbeatInterval := time.Duration(helloData.HeartbeatInterval) * time.Millisecond

	token, err := g.client.AccessToken(ctx)
	if err != nil {
		return err
	}
	writeMu := new(sync.Mutex)
	if err := g.authenticate(conn, writeMu, token); err != nil {
		return err
	}

	heartbeatCtx, cancelHeartbeat := context.WithCancel(ctx)
	defer cancelHeartbeat()
	heartbeatErr := make(chan error, 1)
	go g.heartbeatLoop(heartbeatCtx, conn, writeMu, heartbeatInterval, heartbeatErr)

	for {
		_ = conn.SetReadDeadline(time.Now().Add(heartbeatInterval * 3))
		var payload GatewayPayload
		if err := conn.ReadJSON(&payload); err != nil {
			select {
			case heartbeatWriteErr := <-heartbeatErr:
				return heartbeatWriteErr
			default:
			}
			return fmt.Errorf("read qq gateway payload: %w", err)
		}
		if payload.S != nil {
			g.sessionMu.Lock()
			g.lastSeq = *payload.S
			g.hasSeq = true
			g.sessionMu.Unlock()
		}

		switch payload.Op {
		case opDispatch:
			switch payload.T {
			case "READY":
				var ready ReadyEvent
				if err := json.Unmarshal(payload.D, &ready); err != nil {
					return fmt.Errorf("decode qq ready event: %w", err)
				}
				g.sessionMu.Lock()
				g.sessionID = ready.SessionID
				g.sessionMu.Unlock()
				g.bot.Store(ready.User)
				g.connected.Store(true)
				g.log.Info("QQ Gateway 已就绪", "bot_id", ready.User.ID, "bot_name", ready.User.Username)
			case "RESUMED":
				g.connected.Store(true)
				g.log.Info("QQ Gateway 会话已恢复")
			default:
				if handler != nil {
					if err := handler(ctx, payload); err != nil {
						g.log.Error("处理 QQ 事件失败", "event", payload.T, "error", err)
					}
				}
			}
		case opHeartbeat:
			if err := g.writeHeartbeat(conn, writeMu); err != nil {
				return err
			}
		case opReconnect:
			return fmt.Errorf("qq gateway requested reconnect")
		case opInvalidSession:
			g.sessionMu.Lock()
			g.sessionID = ""
			g.hasSeq = false
			g.sessionMu.Unlock()
			return fmt.Errorf("qq gateway invalidated session")
		case opHeartbeatACK:
			// The read deadline is the liveness check; no additional state is needed.
		}
	}
}

func (g *Gateway) authenticate(conn *websocket.Conn, writeMu *sync.Mutex, token string) error {
	g.sessionMu.Lock()
	sessionID := g.sessionID
	seq := g.lastSeq
	hasSeq := g.hasSeq
	g.sessionMu.Unlock()

	var payload any
	if sessionID != "" && hasSeq {
		payload = map[string]any{
			"op": opResume,
			"d": map[string]any{
				"token":      "QQBot " + token,
				"session_id": sessionID,
				"seq":        seq,
			},
		}
	} else {
		payload = map[string]any{
			"op": opIdentify,
			"d": map[string]any{
				"token":   "QQBot " + token,
				"intents": g.client.Intents(),
				"shard":   []int{0, 1},
				"properties": map[string]string{
					"$os":      runtime.GOOS,
					"$browser": "starbridge",
					"$device":  "starbridge",
				},
			},
		}
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := conn.WriteJSON(payload); err != nil {
		return fmt.Errorf("authenticate qq gateway: %w", err)
	}
	return nil
}

func (g *Gateway) heartbeatLoop(
	ctx context.Context,
	conn *websocket.Conn,
	writeMu *sync.Mutex,
	interval time.Duration,
	errCh chan<- error,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := g.writeHeartbeat(conn, writeMu); err != nil {
				select {
				case errCh <- err:
				default:
				}
				_ = conn.Close()
				return
			}
		}
	}
}

func (g *Gateway) writeHeartbeat(conn *websocket.Conn, writeMu *sync.Mutex) error {
	g.sessionMu.Lock()
	var seq any
	if g.hasSeq {
		seq = g.lastSeq
	}
	g.sessionMu.Unlock()
	writeMu.Lock()
	defer writeMu.Unlock()
	if err := conn.WriteJSON(map[string]any{"op": opHeartbeat, "d": seq}); err != nil {
		return fmt.Errorf("write qq gateway heartbeat: %w", err)
	}
	return nil
}
