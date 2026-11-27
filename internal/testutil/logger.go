// Package testutil 提供进程内集成测试设施：临时 app-dir、mockllm、jevgw 栈与钩子探针。
package testutil

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// Logger 把上游日志写入 w；Fatal 触发 panic 而不是退出进程，便于在测试中定位。
type Logger struct {
	mu    sync.Mutex
	w     io.Writer
	level int
}

var levelRank = map[schemas.LogLevel]int{
	schemas.LogLevelDebug: 0,
	schemas.LogLevelInfo:  1,
	schemas.LogLevelWarn:  2,
	schemas.LogLevelError: 3,
}

// NewLogger 创建 Logger。
func NewLogger(w io.Writer, level schemas.LogLevel) *Logger {
	return &Logger{w: w, level: levelRank[level]}
}

func (l *Logger) log(rank int, tag, msg string, args ...any) {
	if rank < l.level {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.w, "%s %s %s\n", time.Now().UTC().Format("15:04:05.000"), tag, fmt.Sprintf(msg, args...))
}

func (l *Logger) Debug(msg string, args ...any) { l.log(0, "DBG", msg, args...) }
func (l *Logger) Info(msg string, args ...any)  { l.log(1, "INF", msg, args...) }
func (l *Logger) Warn(msg string, args ...any)  { l.log(2, "WRN", msg, args...) }
func (l *Logger) Error(msg string, args ...any) { l.log(3, "ERR", msg, args...) }

// Fatal 记录后 panic。
func (l *Logger) Fatal(msg string, args ...any) {
	l.log(4, "FTL", msg, args...)
	panic(fmt.Sprintf("bifrost fatal: "+msg, args...))
}

func (l *Logger) SetLevel(level schemas.LogLevel) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.level = levelRank[level]
}

func (l *Logger) SetOutputType(schemas.LoggerOutputType) {}

func (l *Logger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}
