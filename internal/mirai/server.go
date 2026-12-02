package mirai

import (
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const maxImageSize = 20 << 20

type Server struct {
	account    int64
	verifyKey  string
	adminToken string
	session    string
	backend    Backend
	log        *slog.Logger
	upgrader   websocket.Upgrader

	mu      sync.Mutex
	clients map[*wsClient]struct{}
	events  []json.RawMessage
}

type wsClient struct {
	conn *websocket.Conn
	send chan []byte
}

type wsRequest struct {
	SyncID  any             `json:"syncId"`
	Command string          `json:"command"`
	Content json.RawMessage `json:"content"`
}

func NewServer(account int64, verifyKey, adminToken string, backend Backend, logger *slog.Logger) (*Server, error) {
	if account <= 0 || verifyKey == "" || backend == nil {
		return nil, fmt.Errorf("mirai server requires account, verify key, and backend")
	}
	if logger == nil {
		logger = slog.Default()
	}
	sessionBytes := make([]byte, 24)
	if _, err := rand.Read(sessionBytes); err != nil {
		return nil, fmt.Errorf("generate mirai session: %w", err)
	}
	return &Server{
		account:    account,
		verifyKey:  verifyKey,
		adminToken: adminToken,
		session:    hex.EncodeToString(sessionBytes),
		backend:    backend,
		log:        logger,
		clients:    make(map[*wsClient]struct{}),
		upgrader: websocket.Upgrader{
			CheckOrigin: func(*http.Request) bool { return true },
		},
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/all", s.handleWebsocket)
	mux.HandleFunc("/verify", s.handleVerify)
	mux.HandleFunc("/bind", s.handleBind)
	mux.HandleFunc("/fetchMessage", s.handleFetchMessage)
	mux.HandleFunc("/uploadImage", s.handleUploadImage)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/admin/mappings", s.handleMappings)
	for _, command := range []string{
		"about", "groupList", "friendList", "memberInfo", "memberList",
		"sendGroupMessage", "sendFriendMessage", "botProfile", "mute", "unmute",
	} {
		command := command
		mux.HandleFunc("/"+command, func(w http.ResponseWriter, r *http.Request) {
			s.handleHTTPCommand(w, r, command)
		})
	}
	return mux
}

func (s *Server) Publish(event any) {
	data, err := json.Marshal(event)
	if err != nil {
		s.log.Error("序列化 mirai 事件失败", "error", err)
		return
	}
	frame, err := json.Marshal(map[string]any{
		"syncId": "-1",
		"data":   json.RawMessage(data),
	})
	if err != nil {
		return
	}

	s.mu.Lock()
	s.events = append(s.events, append(json.RawMessage(nil), data...))
	if len(s.events) > 1000 {
		s.events = append([]json.RawMessage(nil), s.events[len(s.events)-1000:]...)
	}
	for client := range s.clients {
		select {
		case client.send <- frame:
		default:
			_ = client.conn.Close()
			delete(s.clients, client)
		}
	}
	s.mu.Unlock()
}

func (s *Server) handleWebsocket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Query().Get("qq") != strconv.FormatInt(s.account, 10) ||
		r.URL.Query().Get("verifyKey") != s.verifyKey {
		http.Error(w, "authorization failed", http.StatusUnauthorized)
		return
	}
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	client := &wsClient{conn: conn, send: make(chan []byte, 128)}
	s.mu.Lock()
	s.clients[client] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if _, ok := s.clients[client]; ok {
			delete(s.clients, client)
			close(client.send)
		}
		s.mu.Unlock()
		_ = conn.Close()
	}()
	go s.writePump(client)

	handshake, _ := json.Marshal(map[string]any{
		"syncId": "#",
		"data": map[string]any{
			"code":    0,
			"session": s.session,
		},
	})
	client.send <- handshake
	conn.SetReadLimit(32 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	})
	for {
		var request wsRequest
		if err := conn.ReadJSON(&request); err != nil {
			return
		}
		result, commandErr := s.backend.Execute(r.Context(), request.Command, request.Content)
		var data any
		if commandErr != nil {
			data = map[string]any{"code": commandErr.Code, "msg": commandErr.Message}
		} else {
			data = map[string]any{"code": 0, "data": result}
		}
		response, err := json.Marshal(map[string]any{"syncId": request.SyncID, "data": data})
		if err != nil {
			return
		}
		select {
		case client.send <- response:
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) writePump(client *wsClient) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case data, ok := <-client.send:
			_ = client.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if !ok || client.conn.WriteMessage(websocket.TextMessage, data) != nil {
				return
			}
		case <-ticker.C:
			_ = client.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if client.conn.WriteMessage(websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"code": 400, "msg": "method not allowed"})
		return
	}
	var request struct {
		VerifyKey string `json:"verifyKey"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request) != nil || request.VerifyKey != s.verifyKey {
		writeJSON(w, http.StatusOK, map[string]any{"code": 1, "msg": "invalid verify key"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": 0, "session": s.session})
}

func (s *Server) handleBind(w http.ResponseWriter, r *http.Request) {
	var request struct {
		QQ         int64  `json:"qq"`
		SessionKey string `json:"sessionKey"`
	}
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "msg": "invalid request"})
		return
	}
	if request.SessionKey != s.session {
		writeJSON(w, http.StatusOK, map[string]any{"code": 3, "msg": "invalid session"})
		return
	}
	if request.QQ != s.account {
		writeJSON(w, http.StatusOK, map[string]any{"code": 2, "msg": "account not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": 0, "msg": "success"})
}

func (s *Server) handleHTTPCommand(w http.ResponseWriter, r *http.Request, command string) {
	content, err := requestContent(w, r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "msg": err.Error()})
		return
	}
	if command != "about" && contentSession(r, content) != s.session {
		writeJSON(w, http.StatusOK, map[string]any{"code": 3, "msg": "invalid session"})
		return
	}
	result, commandErr := s.backend.Execute(r.Context(), command, content)
	if commandErr != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": commandErr.Code, "msg": commandErr.Message})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": 0, "data": result})
}

func (s *Server) handleFetchMessage(w http.ResponseWriter, r *http.Request) {
	if requestSession(r) != s.session {
		writeJSON(w, http.StatusOK, map[string]any{"code": 3, "msg": "invalid session"})
		return
	}
	count, _ := strconv.Atoi(r.URL.Query().Get("count"))
	if count <= 0 || count > 100 {
		count = 10
	}
	s.mu.Lock()
	if count > len(s.events) {
		count = len(s.events)
	}
	events := append([]json.RawMessage(nil), s.events[:count]...)
	s.events = append([]json.RawMessage(nil), s.events[count:]...)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"code": 0, "data": events})
}

func (s *Server) handleUploadImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"code": 400, "msg": "method not allowed"})
		return
	}
	backend, ok := s.backend.(ImageBackend)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"code": 500, "msg": "image staging is unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImageSize+(1<<20))
	if err := r.ParseMultipartForm(maxImageSize); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "msg": "invalid multipart image"})
		return
	}
	if firstNonEmptyString(r.FormValue("sessionKey"), requestSession(r)) != s.session {
		writeJSON(w, http.StatusOK, map[string]any{"code": 3, "msg": "invalid session"})
		return
	}
	file, header, err := r.FormFile("img")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "msg": "img is required"})
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxImageSize+1))
	if err != nil || len(data) > maxImageSize {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "msg": "image exceeds 20 MiB"})
		return
	}
	result, commandErr := backend.StageImage(r.FormValue("type"), header.Filename, data)
	if commandErr != nil {
		writeJSON(w, http.StatusOK, map[string]any{"code": commandErr.Code, "msg": commandErr.Message})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": 0, "data": result})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	result := map[string]any{"status": "ok", "mirai_clients": s.clientCount()}
	if backend, ok := s.backend.(HealthBackend); ok {
		for key, value := range backend.Health() {
			result[key] = value
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleMappings(w http.ResponseWriter, r *http.Request) {
	if s.adminToken == "" {
		http.NotFound(w, r)
		return
	}
	provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if provided == "" {
		provided = r.Header.Get("X-Admin-Token")
	}
	if !hmac.Equal([]byte(provided), []byte(s.adminToken)) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	backend, ok := s.backend.(MappingBackend)
	if !ok {
		http.Error(w, "mapping state unavailable", http.StatusNotImplemented)
		return
	}
	writeJSON(w, http.StatusOK, backend.Mappings())
}

func (s *Server) clientCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

func requestSession(r *http.Request) string {
	if value := r.URL.Query().Get("sessionKey"); value != "" {
		return value
	}
	return r.Header.Get("sessionKey")
}

func contentSession(r *http.Request, content json.RawMessage) string {
	if session := requestSession(r); session != "" {
		return session
	}
	var value struct {
		SessionKey string `json:"sessionKey"`
	}
	_ = json.Unmarshal(content, &value)
	return value.SessionKey
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func requestContent(w http.ResponseWriter, r *http.Request) (json.RawMessage, error) {
	if r.Method == http.MethodGet {
		values := make(map[string]any)
		for key, items := range r.URL.Query() {
			if key == "sessionKey" || len(items) == 0 {
				continue
			}
			if number, err := strconv.ParseInt(items[0], 10, 64); err == nil {
				values[key] = number
			} else {
				values[key] = items[0]
			}
		}
		return json.Marshal(values)
	}
	if r.Method != http.MethodPost {
		return nil, errors.New("method not allowed")
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(data) {
		return nil, errors.New("invalid JSON request")
	}
	return data, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
