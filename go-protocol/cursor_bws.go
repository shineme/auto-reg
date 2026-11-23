package main

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// browserConn 是浏览器级 CDP 连接的多路复用封装。
//
// 之前的实现是「发一条 → 阻塞读直到匹配到自己的 id」，这条路径会把
// 读到的其它消息（尤其是 Target.attachedToTarget 事件）直接丢掉。
// 现在改成：后台一个读循环，响应按 id 分发给等待者，事件进 evt 队列，
// 这样注入器才能同时「接收 iframe 附加事件」和「发命令」。
type browserConn struct {
	conn *websocket.Conn

	wmu sync.Mutex

	mu   sync.Mutex
	seq  int
	pend map[int]chan map[string]any

	evt    chan map[string]any
	closed chan struct{}
	once   sync.Once
}

func newBrowserConn(conn *websocket.Conn) *browserConn {
	bc := &browserConn{
		conn:   conn,
		pend:   map[int]chan map[string]any{},
		evt:    make(chan map[string]any, 512),
		closed: make(chan struct{}),
	}
	go bc.readLoop()
	return bc
}

func (bc *browserConn) readLoop() {
	for {
		_, raw, err := bc.conn.ReadMessage()
		if err != nil {
			bc.once.Do(func() { close(bc.closed) })
			return
		}
		var msg map[string]any
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if idv, ok := msg["id"].(float64); ok {
			id := int(idv)
			bc.mu.Lock()
			ch, has := bc.pend[id]
			delete(bc.pend, id)
			bc.mu.Unlock()
			if has {
				select {
				case ch <- msg:
				default:
				}
			}
			continue
		}
		if m, _ := msg["method"].(string); m != "" {
			select {
			case bc.evt <- msg:
			default:
			}
		}
	}
}

// send 发一条浏览器级命令并等它的响应。
func (bc *browserConn) send(method string, params map[string]any, sessionID string, timeout time.Duration) (map[string]any, error) {
	if bc == nil {
		return nil, fmt.Errorf("浏览器级连接不可用")
	}
	bc.mu.Lock()
	bc.seq++
	id := bc.seq
	bc.mu.Unlock()

	ch := make(chan map[string]any, 1)
	bc.mu.Lock()
	bc.pend[id] = ch
	bc.mu.Unlock()

	payload := map[string]any{"id": id, "method": method, "params": params}
	if sessionID != "" {
		payload["sessionId"] = sessionID
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	bc.wmu.Lock()
	_ = bc.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err = bc.conn.WriteMessage(websocket.TextMessage, data)
	bc.wmu.Unlock()
	if err != nil {
		bc.mu.Lock()
		delete(bc.pend, id)
		bc.mu.Unlock()
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case m := <-ch:
		return m, nil
	case <-timer.C:
		bc.mu.Lock()
		delete(bc.pend, id)
		bc.mu.Unlock()
		return nil, fmt.Errorf("%s 超时", method)
	case <-bc.closed:
		return nil, fmt.Errorf("浏览器连接已关闭")
	}
}

func (bc *browserConn) close() {
	if bc == nil {
		return
	}
	bc.once.Do(func() { close(bc.closed) })
	_ = bc.conn.Close()
}
