package handler

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// All gateway ping producers write complete SSE blocks. Drop only such blocks
// before real output, including queue/UMQ pings. This keeps HTTP 400 possible
// across account switches. Once a message is written, normal flushing resumes.
// No message content is buffered, rewritten or replayed.
type anthropicPreludeWriter struct{ gin.ResponseWriter }

func (w *anthropicPreludeWriter) Write(p []byte) (int, error) {
	if !w.Written() && isAnthropicPreludePing(string(p)) {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}
func (w *anthropicPreludeWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
func (w *anthropicPreludeWriter) Flush() {
	if w.Written() {
		w.ResponseWriter.Flush()
	}
}
func isAnthropicPreludePing(s string) bool {
	if !strings.HasSuffix(s, "\n\n") {
		return false
	}
	seen := false
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "", strings.HasPrefix(line, ":"):
			seen = true
		case line == "event: ping":
			seen = true
		case strings.HasPrefix(line, "data:"):
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if gjson.Get(data, "type").String() != "ping" {
				return false
			}
			seen = true
		default:
			return false
		}
	}
	return seen
}
