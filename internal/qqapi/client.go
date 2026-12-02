package qqapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"starbridge/internal/config"
)

const maxAPIResponseSize = 8 << 20

type Client struct {
	appID        string
	clientSecret string
	apiBase      *url.URL
	tokenURL     string
	gatewayURL   string
	intents      uint32
	http         *http.Client
	log          *slog.Logger

	tokenMu     sync.Mutex
	accessToken string
	tokenExpiry time.Time
	limiter     *sendLimiter

	mediaMu    sync.Mutex
	mediaCache map[string]cachedMedia
}

func NewClient(cfg config.QQConfig, globalInterval, targetInterval time.Duration, logger *slog.Logger) (*Client, error) {
	base, err := url.Parse(strings.TrimRight(cfg.APIBase, "/"))
	if err != nil {
		return nil, fmt.Errorf("parse qq.api_base: %w", err)
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, fmt.Errorf("qq.api_base must use http or https")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		appID:        cfg.AppID,
		clientSecret: cfg.ClientSecret,
		apiBase:      base,
		tokenURL:     cfg.TokenURL,
		gatewayURL:   cfg.GatewayURL,
		intents:      cfg.Intents,
		http: &http.Client{
			Timeout: 30 * time.Second,
		},
		log:        logger,
		limiter:    newSendLimiter(globalInterval, targetInterval),
		mediaCache: make(map[string]cachedMedia),
	}, nil
}

func (c *Client) Intents() uint32 {
	return c.intents
}

func (c *Client) Gateway(ctx context.Context) (string, error) {
	if c.gatewayURL != "" {
		return c.gatewayURL, nil
	}
	var result GatewayInfo
	if err := c.doJSON(ctx, http.MethodGet, "/gateway", nil, &result, true); err != nil {
		return "", err
	}
	if result.URL == "" {
		return "", fmt.Errorf("qq gateway response did not contain url")
	}
	return result.URL, nil
}

func (c *Client) Bot(ctx context.Context) (BotUser, error) {
	var result BotUser
	err := c.doJSON(ctx, http.MethodGet, "/users/@me", nil, &result, true)
	return result, err
}

func (c *Client) SendGroup(ctx context.Context, groupOpenID string, message SendRequest) (SendResponse, error) {
	if err := c.limiter.Wait(ctx, "group:"+groupOpenID); err != nil {
		return SendResponse{}, err
	}
	var result SendResponse
	path := "/v2/groups/" + url.PathEscape(groupOpenID) + "/messages"
	err := c.doJSON(ctx, http.MethodPost, path, message, &result, true)
	return result, err
}

func (c *Client) SendUser(ctx context.Context, userOpenID string, message SendRequest) (SendResponse, error) {
	if err := c.limiter.Wait(ctx, "user:"+userOpenID); err != nil {
		return SendResponse{}, err
	}
	var result SendResponse
	path := "/v2/users/" + url.PathEscape(userOpenID) + "/messages"
	err := c.doJSON(ctx, http.MethodPost, path, message, &result, true)
	return result, err
}

// SetMemberMute 调用官方群成员禁言接口。官方限制：机器人必须是群管理员，
// 只能操作普通成员（群主/管理员/机器人无效），单次最多 20 人，最长 30 天。
func (c *Client) SetMemberMute(ctx context.Context, groupOpenID string, members []SetMemberMuteState) error {
	if len(members) == 0 {
		return fmt.Errorf("qq mute requires at least one member")
	}
	if len(members) > 20 {
		return fmt.Errorf("qq mute accepts at most 20 members per call")
	}
	path := "/v2/groups/" + url.PathEscape(groupOpenID) + "/restrict_chat_setting"
	return c.doJSON(ctx, http.MethodPost, path, map[string]any{"members": members}, nil, true)
}

// GroupBotState 查询机器人在该群的真实身份与推送开关。
// 官方文档里 bot_state 的 member_role 指机器人自身，是判断能否 @全体成员的权威来源。
func (c *Client) GroupBotState(ctx context.Context, groupOpenID string) (GroupBotState, error) {
	var result GroupBotState
	path := "/v2/groups/" + url.PathEscape(groupOpenID) + "/bot_state"
	err := c.doJSON(ctx, http.MethodGet, path, nil, &result, true)
	return result, err
}

func (c *Client) AccessToken(ctx context.Context) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.accessToken != "" && time.Until(c.tokenExpiry) > 90*time.Second {
		return c.accessToken, nil
	}

	body, err := json.Marshal(map[string]string{
		"appId":        c.appID,
		"clientSecret": c.clientSecret,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "StarBridge/0.1")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("request qq access token: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseSize))
	if err != nil {
		return "", fmt.Errorf("read qq access token response: %w", err)
	}
	var result struct {
		AccessToken string    `json:"access_token"`
		ExpiresIn   flexInt64 `json:"expires_in"`
		Code        int64     `json:"code"`
		Message     string    `json:"message"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("decode qq access token response (http=%d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || result.Code != 0 || result.AccessToken == "" {
		return "", &APIError{StatusCode: resp.StatusCode, Code: result.Code, Message: result.Message, Body: string(data)}
	}
	expires := time.Duration(result.ExpiresIn) * time.Second
	if expires <= 0 {
		expires = 2 * time.Hour
	}
	c.accessToken = result.AccessToken
	c.tokenExpiry = time.Now().Add(expires)
	return c.accessToken, nil
}

func (c *Client) invalidateToken() {
	c.tokenMu.Lock()
	c.accessToken = ""
	c.tokenExpiry = time.Time{}
	c.tokenMu.Unlock()
}

func (c *Client) doJSON(ctx context.Context, method, path string, input, output any, auth bool) error {
	var body []byte
	var err error
	if input != nil {
		body, err = json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encode qq api request: %w", err)
		}
	}

	endpoint := c.apiBase.ResolveReference(&url.URL{Path: path}).String()
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("create qq api request: %w", err)
		}
		if input != nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "StarBridge/0.1")
		if auth {
			token, err := c.AccessToken(ctx)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "QQBot "+token)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("call qq api %s %s: %w", method, path, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseSize))
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read qq api response: %w", readErr)
		}
		if resp.StatusCode == http.StatusUnauthorized && auth && attempt == 0 {
			c.invalidateToken()
			continue
		}
		if err := decodeAPIResponse(resp.StatusCode, resp.Header, data, output); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("qq api authentication retry exhausted")
}

func decodeAPIResponse(status int, header http.Header, data []byte, output any) error {
	var envelope struct {
		ErrCode int64  `json:"err_code"`
		Code    int64  `json:"code"`
		Message string `json:"message"`
		TraceID string `json:"trace_id"`
	}
	if len(data) != 0 {
		_ = json.Unmarshal(data, &envelope)
	}
	code := envelope.ErrCode
	if code == 0 {
		code = envelope.Code
	}
	if status < 200 || status >= 300 || code != 0 {
		traceID := firstNonEmpty(envelope.TraceID, header.Get("X-Tps-trace-ID"))
		return &APIError{StatusCode: status, Code: code, Message: envelope.Message, TraceID: traceID, Body: string(data)}
	}
	if output == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, output); err != nil {
		return fmt.Errorf("decode qq api response: %w", err)
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

type sendLimiter struct {
	mu             sync.Mutex
	globalInterval time.Duration
	targetInterval time.Duration
	globalNext     time.Time
	targetNext     map[string]time.Time
}

func newSendLimiter(globalInterval, targetInterval time.Duration) *sendLimiter {
	return &sendLimiter{
		globalInterval: globalInterval,
		targetInterval: targetInterval,
		targetNext:     make(map[string]time.Time),
	}
}

func (l *sendLimiter) Wait(ctx context.Context, target string) error {
	l.mu.Lock()
	now := time.Now()
	when := now
	if l.globalNext.After(when) {
		when = l.globalNext
	}
	if next := l.targetNext[target]; next.After(when) {
		when = next
	}
	l.globalNext = when.Add(l.globalInterval)
	l.targetNext[target] = when.Add(l.targetInterval)
	l.mu.Unlock()

	if !when.After(now) {
		return nil
	}
	timer := time.NewTimer(time.Until(when))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
