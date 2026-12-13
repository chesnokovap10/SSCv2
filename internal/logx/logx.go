// Package logx is a tiny file logger shared by the tray, engine and service.
//
// Debug mode (Settings > Debug journal, "ssc.exe ctl debug on", or SSCV2_DEBUG=1):
// Dbgf lines are written too, and every line of every process (tray, engine,
// helper) is also appended to logs\debug.log - one time-ordered journal of
// mode switches, device exchanges and volume changes.
package logx

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	mu       sync.Mutex
	out      io.Writer = os.Stderr
	tag      string
	dir      string
	dbgFile  io.WriteCloser
	captures = make(map[*[]string]struct{})
	debugOn  atomic.Bool
	startPID = os.Getpid()
)

const (
	rotateSize      = 4 << 20
	debugRotateSize = 64 << 20
	DebugLogName    = "debug.log"
)

// Open directs the log to dir\name (rotated at 4 MB). tag prefixes
// every line ("tray", "engine").
func Open(d, name, t string) {
	mu.Lock()
	defer mu.Unlock()
	tag, dir = t, d
	path := filepath.Join(d, name)
	f, err := openJournal(path, rotateSize)
	if err != nil {
		return
	}
	if old, ok := out.(io.Closer); ok && out != os.Stderr {
		old.Close()
	}
	out = f
	if os.Getenv("SSCV2_DEBUG") == "1" {
		setDebugLocked(true)
	}
}

// SetDebug turns the debug journal on or off for this process.
func SetDebug(on bool) {
	mu.Lock()
	defer mu.Unlock()
	setDebugLocked(on)
}

func setDebugLocked(on bool) {
	if on == debugOn.Load() {
		return
	}
	if on && dir != "" {
		path := filepath.Join(dir, DebugLogName)
		// The journal lock coordinates writes and rotation across processes.
		if f, err := openJournal(path, debugRotateSize); err == nil {
			dbgFile = f
		}
	}
	debugOn.Store(on)
	line := fmt.Sprintf("%s [%s] debug journal %s (pid %d)\n", now(), tag, map[bool]string{true: "on", false: "off"}[on], startPID)
	if dbgFile != nil {
		_, _ = io.WriteString(dbgFile, line)
	}
	_, _ = io.WriteString(out, line)
	if !on && dbgFile != nil {
		dbgFile.Close()
		dbgFile = nil
	}
}

// Debug reports whether debug mode is on.
func Debug() bool { return debugOn.Load() }

func now() string { return time.Now().Format("2006-01-02 15:04:05.000") }

type entry struct{ at, kind, msg string }
type spool struct {
	lines   chan entry
	dropped atomic.Uint64
	done    chan struct{}
	gate    sync.RWMutex
	stopped bool
}

var active atomic.Pointer[spool]

// Async is for the streaming process only. The service uses synchronous
// Capture and must not lose log entries in helper responses.
func Async() func() {
	a := &spool{lines: make(chan entry, 1024), done: make(chan struct{})}
	if !active.CompareAndSwap(nil, a) {
		return func() {}
	}
	go func() {
		defer close(a.done)
		for line := range a.lines {
			writeNow(line)
			if count := a.dropped.Swap(0); count > 0 {
				writeNow(entry{now(), "", fmt.Sprintf("log queue full: dropped %d lines", count)})
			}
		}
	}()
	return func() {
		if !active.CompareAndSwap(a, nil) {
			return
		}
		a.gate.Lock()
		a.stopped = true
		close(a.lines)
		a.gate.Unlock()
		<-a.done
	}
}

func write(kind, msg string) {
	e := entry{now(), kind, msg}
	if a := active.Load(); a != nil {
		a.gate.RLock()
		if !a.stopped {
			select {
			case a.lines <- e:
			default:
				a.dropped.Add(1)
			}
			a.gate.RUnlock()
			return
		}
		a.gate.RUnlock()
	}
	writeNow(e)
}

func writeNow(e entry) {
	mu.Lock()
	defer mu.Unlock()
	line := e.at + " [" + tag + "]" + e.kind + " " + e.msg + "\n"
	_, _ = io.WriteString(out, line)
	if dbgFile != nil {
		_, _ = io.WriteString(dbgFile, line)
	}
	for capture := range captures {
		*capture = append(*capture, strings.TrimRight(line, "\n"))
	}
}

// Printf writes one timestamped line.
func Printf(format string, args ...any) { write("", fmt.Sprintf(format, args...)) }

// Dbgf writes a line only in debug mode. cat groups lines ("mode", "vol",
// "dev", "hci", "avrcp", ...) so the journal can be filtered with findstr.
func Dbgf(cat, format string, args ...any) {
	if !debugOn.Load() {
		return
	}
	write(" "+cat+":", fmt.Sprintf(format, args...))
}

// Capture collects the lines written until the returned function is
// called (the helper service hands them back to the tray in debug mode).
func Capture() func() []string {
	mu.Lock()
	var lines []string
	captures[&lines] = struct{}{}
	mu.Unlock()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		delete(captures, &lines)
		return lines
	}
}

// Writer returns the current destination (for redirecting other loggers).
func Writer() io.Writer {
	mu.Lock()
	defer mu.Unlock()
	return out
}

// Close closes the log files (uninstall deletes the folder); later lines go
// to stderr.
func Close() {
	mu.Lock()
	defer mu.Unlock()
	if f, ok := out.(io.Closer); ok && out != os.Stderr {
		f.Close()
	}
	out = os.Stderr
	if dbgFile != nil {
		dbgFile.Close()
		dbgFile = nil
	}
}
