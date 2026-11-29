package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// logLevel controls how much detail is written to the log file and UI ring.
type logLevel int

const (
	levelDebug logLevel = iota
	levelInfo
	levelWarn
	levelError
)

func (l logLevel) String() string {
	switch l {
	case levelDebug:
		return "DBG"
	case levelInfo:
		return "INF"
	case levelWarn:
		return "WRN"
	case levelError:
		return "ERR"
	}
	return "???"
}

// ringCapacity is how many recent log lines are kept in memory for the Log tab.
const ringCapacity = 250

// logFileMaxAge is how long daily log files are kept on disk.
const logFileMaxAge = 7 * 24 * time.Hour

// logger writes timestamped lines to a daily file under %LocalAppData%\Msfwr\logs
// and keeps the most recent lines in a thread-safe ring buffer for the UI.
type logger struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	day      string
	ring     []string
	ringHead int
	level    logLevel
}

var log = &logger{level: levelDebug}

// logDir returns %LocalAppData%\Msfwr\logs, creating it if necessary.
func logDir() (string, error) {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		local = os.Getenv("USERPROFILE")
		if local == "" {
			return "", errors.New("no LOCALAPPDATA or USERPROFILE")
		}
		local = filepath.Join(local, "AppData", "Local")
	}
	dir := filepath.Join(local, "Msfwr", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// rotate opens (or reopens) the log file for today and removes files older than
// logFileMaxAge. It is safe to call repeatedly: the file is only reopened when
// the date changes.
func (l *logger) rotate() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rotateLocked()
}

func (l *logger) rotateLocked() error {
	today := time.Now().Format("2006-01-02")
	if l.file != nil && l.day == today {
		return nil
	}
	dir, err := logDir()
	if err != nil {
		return err
	}
	if l.file != nil {
		l.file.Close()
		l.file = nil
	}
	path := filepath.Join(dir, "msfwr-"+today+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	l.file = f
	l.path = path
	l.day = today
	// Best-effort cleanup of old logs; failure here should not stop logging.
	entries, _ := os.ReadDir(dir)
	cutoff := time.Now().Add(-logFileMaxAge)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

// write records one line at the given level.
func (l *logger) write(level logLevel, format string, args ...any) {
	if level < l.level {
		return
	}
	line := fmt.Sprintf(format, args...)
	text := time.Now().Format("15:04:05.000") + " " + level.String() + " " + line
	// Strip any embedded newlines so each log entry occupies exactly one line
	// (the UI ring and file parsers both assume single-line records).
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	l.mu.Lock()
	defer l.mu.Unlock()
	// Rotation failure is non-fatal: we still keep the line in the ring.
	_ = l.rotateLocked()
	if l.file != nil {
		_, _ = fmt.Fprintln(l.file, text)
	}
	if l.ring == nil {
		l.ring = make([]string, ringCapacity)
	}
	l.ring[l.ringHead] = text
	l.ringHead = (l.ringHead + 1) % ringCapacity
}

// lines returns the most recent log lines, newest last, up to ringCapacity.
func (l *logger) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ring == nil {
		return nil
	}
	n := ringCapacity
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		idx := (l.ringHead + i) % ringCapacity
		if l.ring[idx] == "" {
			continue
		}
		out = append(out, l.ring[idx])
	}
	return out
}

// Logf is the public logging entry point used by the rest of the host.
func Logf(level logLevel, format string, args ...any) { log.write(level, format, args...) }

// convenience wrappers matching the usual Go pattern.
func Debug(format string, args ...any) { Logf(levelDebug, format, args...) }
func Info(format string, args ...any)  { Logf(levelInfo, format, args...) }
func Warn(format string, args ...any)  { Logf(levelWarn, format, args...) }
func Error(format string, args ...any) { Logf(levelError, format, args...) }

// logPath returns the current log file path, or an empty string when no log
// file is open yet.
func logPath() string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.path
}
