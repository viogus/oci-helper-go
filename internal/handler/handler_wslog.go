package handler

import (
	"bufio"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

var logWSUpgrader = websocket.Upgrader{
	CheckOrigin: sameOriginWS,
}

type logWSMsg struct {
	Type  string   `json:"type"`
	Data  string   `json:"data,omitempty"`
	Time  string   `json:"time,omitempty"`
	Lines []string `json:"lines,omitempty"`
}

// resolveAllowedLogFile validates path against allowed log directories and
// explicitly denies KeysDir (even when nested under /app/oci-helper).
func (s *Server) resolveAllowedLogFile(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	cleanPath, evalErr := filepath.EvalSymlinks(raw)
	if evalErr != nil {
		cleanPath = filepath.Clean(raw)
	}
	// Never allow reading files from the OCI keys directory.
	if s.cfg.KeysDir != "" {
		keysClean := filepath.Clean(s.cfg.KeysDir)
		if evalKeys, err := filepath.EvalSymlinks(keysClean); err == nil {
			keysClean = evalKeys
		}
		if cleanPath == keysClean || strings.HasPrefix(cleanPath, keysClean+string(os.PathSeparator)) {
			return "", false
		}
	}
	allowed := []string{
		"/app/oci-helper/",
		"/var/log/",
	}
	if s.cfg.DBPath != "" {
		dbDir := filepath.Dir(filepath.Clean(s.cfg.DBPath))
		if evalDBDir, err := filepath.EvalSymlinks(dbDir); err == nil {
			dbDir = evalDBDir
		}
		allowed = append(allowed, dbDir+string(os.PathSeparator))
	}
	for _, prefix := range allowed {
		if strings.HasPrefix(cleanPath, prefix) {
			return cleanPath, true
		}
	}
	return "", false
}

// handleLogWS streams log file updates over WebSocket.
// GET /api/logs/ws?tail=100
func (s *Server) handleLogWS(w http.ResponseWriter, r *http.Request) {
	tail := 100
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 2000 {
			tail = n
		}
	}

	conn, err := logWSUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[wslog] upgrade error: %v", err)
		return
	}
	defer conn.Close()
	conn.SetReadLimit(4096)

	var wsWriteMu sync.Mutex
	sendMsg := func(msg logWSMsg) error {
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		return sendLogWS(conn, msg)
	}

	// 60s read deadline, reset on pong
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	logFile := s.cfg.LogFile
	if logFile == "" {
		sendMsg(logWSMsg{Type: "error", Data: "log file not configured"})
		return
	}
	resolvedLog, pathOK := s.resolveAllowedLogFile(logFile)
	if !pathOK {
		sendMsg(logWSMsg{Type: "error", Data: "log file outside allowed directories"})
		return
	}
	f, err := os.Open(resolvedLog)
	if err != nil {
		s.logf(r, "wslog open error: %v", err)
		sendMsg(logWSMsg{Type: "error", Data: "cannot open log file"})
		return
	}
	// Use closure-based defer so the latest f is always closed on exit,
	// even after log rotation reassigns f. Guard against nil (reopen failure).
	defer func() {
		if f != nil {
			f.Close()
		}
	}()

	// Send last N lines as initial batch (bounded to last 1 MiB)
	initLines, _, _ := readBoundedLogTail(resolvedLog, tail, 1<<20)
	if len(initLines) > 0 {
		sendMsg(logWSMsg{Type: "init", Lines: initLines})
	}

	// Seek to end for live tail
	f.Seek(0, io.SeekEnd)
	lastSize, _ := f.Seek(0, io.SeekCurrent)

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	// Read goroutine to detect client disconnect
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer recoverBackground("log-ws-reader")
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				return
			}
		}
	}()

	// Reuse a bounded scanner buffer across ticks instead of allocating 1 MiB every 500ms.
	scanBuf := make([]byte, 64*1024)

	for {
		select {
		case <-done:
			return
		case <-pingTicker.C:
			wsWriteMu.Lock()
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			err := conn.WriteMessage(websocket.PingMessage, nil)
			wsWriteMu.Unlock()
			if err != nil {
				return
			}
		case <-ticker.C:
			fi, err := os.Stat(resolvedLog)
			if err != nil {
				continue
			}
			if fi.Size() < lastSize {
				// File was truncated/rotated — re-validate path containment and reopen.
				if err := sendMsg(logWSMsg{Type: "reset"}); err != nil {
					return
				}
				f.Close()
				f = nil
				revalidated, pathOK := s.resolveAllowedLogFile(logFile)
				if !pathOK {
					sendMsg(logWSMsg{Type: "error", Data: "log file outside allowed directories"})
					return
				}
				resolvedLog = revalidated
				var openErr error
				f, openErr = os.Open(resolvedLog)
				if openErr != nil {
					s.logf(r, "wslog reopen error: %v", openErr)
					sendMsg(logWSMsg{Type: "error", Data: "cannot reopen log file"})
					return
				}
				if newFI, statErr := f.Stat(); statErr == nil {
					fi = newFI
				}
				lastSize = 0
			}
			if fi.Size() > lastSize {
				f.Seek(lastSize, io.SeekStart)
				scanner := bufio.NewScanner(f)
				scanner.Buffer(scanBuf, 256*1024)
				for scanner.Scan() {
					line := scanner.Text()
					if err := sendMsg(logWSMsg{
						Type: "line",
						Data: line,
						Time: time.Now().Format(time.RFC3339),
					}); err != nil {
						return
					}
				}
				if sErr := scanner.Err(); sErr != nil {
					log.Printf("[wslog] scan error: %v", sErr)
				}
				lastSize, _ = f.Seek(0, io.SeekCurrent)
			}
		}
	}
}

// readBoundedLogTail reads up to maxBytes from the end of path and returns the
// last tail lines without loading unbounded files into memory.
func readBoundedLogTail(path string, tail int, maxBytes int64) ([]string, bool, bool) {
	if tail <= 0 {
		return nil, false, true
	}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return nil, false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, false
	}
	defer f.Close()
	truncated := false
	readSize := fi.Size()
	if readSize > maxBytes {
		readSize = maxBytes
		truncated = true
		if _, err := f.Seek(-readSize, io.SeekEnd); err != nil {
			return nil, false, false
		}
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false, false
	}
	lines := strings.Split(string(buf), "\n")
	start := 0
	if len(lines) > tail {
		start = len(lines) - tail
	}
	return lines[start:], truncated, true
}

func sendLogWS(conn *websocket.Conn, msg logWSMsg) error {
	data, _ := json.Marshal(msg)
	conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, data)
}

// readLastNLines reads the last n lines from a file using reverse-chunk
// scanning. It avoids loading the entire file into memory for large logs.
func readLastNLines(f *os.File, n int) []string {
	if n <= 0 {
		return nil
	}
	// Ring buffer of last n lines — single pass, O(n) memory.
	ring := make([]string, n)
	idx := 0
	total := 0

	f.Seek(0, io.SeekStart)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		ring[idx] = scanner.Text()
		idx = (idx + 1) % n
		total++
	}

	if total < n {
		n = total
	}

	// Reconstruct in order from ring buffer.
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		line := ring[(idx+i)%n]
		if line != "" || total >= n {
			out = append(out, line)
		}
	}
	return out
}
