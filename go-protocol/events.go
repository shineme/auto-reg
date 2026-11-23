package main

import (
	"sync"
	"time"
)

// EventSink 是事件发射的抽象：桌面版接 Wails EventsEmit，Web 版接 WebSocket 广播。
type EventSink func(event string, data any)

var (
	eventSinkMu sync.RWMutex
	eventSinkFn EventSink
)

func SetEventSink(fn EventSink) {
	eventSinkMu.Lock()
	eventSinkFn = fn
	eventSinkMu.Unlock()
}

func emitEvent(event string, data any) {
	eventSinkMu.RLock()
	fn := eventSinkFn
	eventSinkMu.RUnlock()
	if fn != nil {
		fn(event, data)
	}
}

// 日志环形缓冲：WebSocket 推送的 batch:log 只在页面打开时才有人看，
// 排障时（比如从 SSH 上跑批量）看不到任何日志。
// 这里把最近若干条日志留在内存里，通过 GetRecentLogs API 暴露出来。
type recentLog struct {
	Time    string `json:"time"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

const recentLogCapacity = 800

var (
	recentLogsMu sync.Mutex
	recentLogs   []recentLog
)

// appendRecentLog 记一条日志到环形缓冲。
func appendRecentLog(level, msg string) {
	recentLogsMu.Lock()
	defer recentLogsMu.Unlock()
	recentLogs = append(recentLogs, recentLog{
		Time:    time.Now().Format("15:04:05"),
		Level:   level,
		Message: msg,
	})
	if len(recentLogs) > recentLogCapacity {
		recentLogs = recentLogs[len(recentLogs)-recentLogCapacity:]
	}
}

// GetRecentLogs 返回最近的批量日志（最新的在最后）。
func GetRecentLogs(limit int) []recentLog {
	if limit <= 0 || limit > recentLogCapacity {
		limit = 200
	}
	recentLogsMu.Lock()
	defer recentLogsMu.Unlock()
	if len(recentLogs) <= limit {
		out := make([]recentLog, len(recentLogs))
		copy(out, recentLogs)
		return out
	}
	out := make([]recentLog, limit)
	copy(out, recentLogs[len(recentLogs)-limit:])
	return out
}
