package engine

import (
	"encoding/json"
	"github.com/gorilla/websocket"
	"net/http"
	"strings"
	"sync"
	"time"
)

// FrontendWSServer 前端WebSocket服务器
type FrontendWSServer struct {
	mu       sync.RWMutex
	writeMu  sync.Mutex // 写锁，防止并发写panic
	clients  map[*websocket.Conn]bool
	upgrader websocket.Upgrader
	addr     string
}

// NewFrontendWSServer 创建前端WS服务器
func NewFrontendWSServer(addr string) *FrontendWSServer {
	return &FrontendWSServer{
		clients: make(map[*websocket.Conn]bool),
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		},
		addr: addr,
	}
}

// Handler 返回HTTP handler用于挂载到主mux
func (s *FrontendWSServer) Handler() http.HandlerFunc {
	return s.handleWS
}

// Start 启动独立WS服务器（备用，推荐用Handler挂到主mux）
func (s *FrontendWSServer) Start() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleWS)
	go func() {
		logInfo("frontend-ws", "[前端WS] 启动 %s", s.addr)
		if err := http.ListenAndServe(s.addr, mux); err != nil { // [非关键] degrade
			logError("frontend-ws", "[前端WS] 服务器错误: %v", err)
		}
	}()
}

// Broadcast 向所有客户端广播消息（快照模式，避免ABBA死锁）
func (s *FrontendWSServer) Broadcast(msgType string, data interface{}) {
	msg := map[string]interface{}{
		"type": msgType,
		"data": data,
	}
	jsonData, err := json.Marshal(msg)
	if err != nil { // [非关键] degrade
		// [P2-13] 原静默 return: 广播序列化失败=整条消息丢失, 必须留痕
		logWarn("frontend-ws", "[广播] 消息序列化失败(type=%s): %v", msgType, err)
		return
	}

	// 先收集连接快照
	s.mu.RLock()
	conns := make([]*websocket.Conn, 0, len(s.clients))
	for conn := range s.clients {
		conns = append(conns, conn)
	}
	s.mu.RUnlock()

	// 写入（writeMu锁，不持mu锁）
	s.writeMu.Lock()
	for _, conn := range conns {
		// [2026-09-13 P0-5 审计修复] 写超时: 慢客户端(页面假死/网络半开)会让无 deadline 的
		//   WriteMessage 永久阻塞并钉死 writeMu => 同步广播挂死主循环(不扫描/不开仓/不监控)。
		//   2 秒写不出去即判死连接移除。
		conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, jsonData); err != nil { // [非关键] degrade
			s.markDead(conn, "[广播] 写失败(type=%s), 移除死连接: %v", msgType, err)
		}
	}
	s.writeMu.Unlock()
}

// markDead [2026-09-29] 原子移除死连接: 先从在册表删除再判断"我是不是第一个发现的"——
//   只有第一个记日志。原实现多个广播协程各记一条"移除死连接", 同端口一秒刷 N 条告警(实测)。
func (s *FrontendWSServer) markDead(conn *websocket.Conn, format string, args ...interface{}) {
	s.mu.Lock()
	_, known := s.clients[conn]
	delete(s.clients, conn)
	s.mu.Unlock()
	conn.Close()
	if known {
		logWarn("frontend-ws", format, args...)
	}
}

// BroadcastTick 批量推送价格更新
func (s *FrontendWSServer) BroadcastTick(ticks map[string]interface{}) {
	s.Broadcast("tick_batch", ticks)
}

// BroadcastLog 推送日志到前端（engine_log格式，不包data层）
// 锁顺序：先mu.RLock()收集连接，释放mu，再writeMu.Lock()写入（避免ABBA死锁）
func (s *FrontendWSServer) BroadcastLog(msg string) {
	now := time.Now().Format("15:04:05")
	level := "info"
	// 扫描整条消息匹配关键 tag，兼容 [引擎] [信号] 这种多中括号前缀。
	// 原逻辑只取第一个中括号内容当 tag，被 [引擎] 前缀截错，导致信号/排序日志
	// 被归为 info 在前端隐藏。现在按"包含"匹配，[信号]/[排序后] 都能显示。
	switch {
	// error 分支必须排在最前：否则"开仓失败"会先命中 success 分支被标绿。
	case strings.Contains(msg, "失败") || strings.Contains(msg, "错误"):
		level = "error"
	case strings.Contains(msg, "平仓") || strings.Contains(msg, "止损") || strings.Contains(msg, "止盈"):
		level = "warning"
	case strings.Contains(msg, "信号") || strings.Contains(msg, "排序") || strings.Contains(msg, "开仓"):
		level = "success"
	}

	jsonData, err := json.Marshal(map[string]interface{}{
		"type":    "engine_log",
		"level":   level,
		"time":    now,
		"message": msg,
	})
	if err != nil { // [非关键] degrade
		// [P2-13] 原静默 return: 日志广播失败=前端看不到这条日志, 必须留痕
		logWarn("frontend-ws", "[广播] 日志序列化失败: %v (前60字节=%.60s)", err, msg)
		return
	}

	// 先收集连接快照（mu读锁），释放后再写（writeMu锁）
	s.mu.RLock()
	conns := make([]*websocket.Conn, 0, len(s.clients))
	for conn := range s.clients {
		conns = append(conns, conn)
	}
	s.mu.RUnlock()

	// 写入（writeMu锁，不持mu锁→避免ABBA死锁）
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for _, conn := range conns {
		// [2026-09-29] 原缺 SetWriteDeadline → 沿用 Broadcast 留下的过期 deadline,
		//   写入瞬间 i/o timeout 且同端口刷屏。每轮重设 2s。
		conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if err := conn.WriteMessage(websocket.TextMessage, jsonData); err != nil { // [非关键] degrade
			s.markDead(conn, "[广播] 日志写失败, 移除死连接: %v", err)
		}
	}
}

// SendInit 发送初始化数据
func (s *FrontendWSServer) SendInit(conn *websocket.Conn, prices map[string]interface{}) {
	msg := map[string]interface{}{
		"type": "init",
		"data": prices,
	}
	jsonData, err := json.Marshal(msg)
	if err != nil { // [P2-13] 原静默吞错(`jsonData, _ :=`)
		logWarn("frontend-ws", "[前端WS] init序列化失败: %v", err)
		return
	}
	s.writeMu.Lock()
	if werr := conn.WriteMessage(websocket.TextMessage, jsonData); werr != nil {
		// [P2-13] 原静默吞错(返回值未检查)
		logWarn("frontend-ws", "[前端WS] init写失败: %v", werr)
	}
	s.writeMu.Unlock()
}

// handleWS 处理WS连接
func (s *FrontendWSServer) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil { // [非关键] degrade
		// [P2-13] 原静默 return: 升级失败含握手/协议错误, 必须留痕
		logWarn("frontend-ws", "[前端WS] 连接升级失败: %v", err)
		return
	}

	s.mu.Lock()
	s.clients[conn] = true
	clientCount := len(s.clients)
	s.mu.Unlock()
	logInfo("frontend-ws", "[前端WS] 新连接 (共%d个)", clientCount)

	// 发送init消息（空数据，后续通过tick_batch更新）
	initMsg := map[string]interface{}{"type": "init", "data": map[string]interface{}{}}
	initData, err := json.Marshal(initMsg)
	if err != nil { // [P2-13] 原静默吞错(`initData, _ :=`)
		logWarn("frontend-ws", "[前端WS] init序列化失败: %v", err)
	} else {
		s.writeMu.Lock()
		if werr := conn.WriteMessage(websocket.TextMessage, initData); werr != nil {
			logWarn("frontend-ws", "[前端WS] init写失败: %v", werr)
		}
		s.writeMu.Unlock()
	}

	// 读取消息（处理subscribe）
	go s.readMessages(conn)
}

// readMessages 读取客户端消息
func (s *FrontendWSServer) readMessages(conn *websocket.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.clients, conn)
		s.mu.Unlock()
		conn.Close()
	}()

	for {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		_, message, err := conn.ReadMessage()
		if err != nil { // [非关键] degrade
			// [P2-13] 原静默 return: 客户端断开/超时也留痕(错误值区分主动关闭与异常)
			logWarn("frontend-ws", "[前端WS] 客户端读结束: %v", err)
			return
		}

		// 处理subscribe消息
		var msg struct {
			Action  string   `json:"action"`
			Symbols []string `json:"symbols"`
		}
		if err := json.Unmarshal(message, &msg); err != nil { // [非关键] degrade
			// [P2-13] 原静默 continue: 客户端发来非预期帧要留痕(30s节流)
			logWarnThrottled("err-frontend-msg-unmarshal", 30*time.Second, "frontend-ws",
				"[前端WS] 客户端消息解析失败: %v (帧前60字节=%.60s)", err, message)
			continue
		}
		// 暂时忽略subscribe，广播所有价格
		_ = msg
	}
}

// ClientCount 当前连接数
func (s *FrontendWSServer) ClientCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.clients)
}
