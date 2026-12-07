package blitecore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"blite/internal/logbuf"
	"blite/internal/metrics"
	"blite/internal/redact"
)

// The app's log is the desktop's: slog text lines through redact and
// logbuf, in segments blite-<time>-<pid>.log in the log dir, a new one every
// segEvery or segMax, kept for keepFor (at most keepMax files). Kotlin logs
// into the same lines (Log). Fd 2 is the current segment too, so a Go crash
// traceback lands there and is reported on the next start; our lines also
// go to logcat (tag GoLog), where gomobile had fd 2.
const (
	segEvery = time.Hour
	segMax   = 20 << 20
	keepFor  = 7 * 24 * time.Hour
	keepMax  = 50
)

// Log levels for Log, as android.util.Log's.
const (
	LevelDebug = 3
	LevelInfo  = 4
	LevelWarn  = 5
	LevelError = 6
)

var logs struct {
	mu     sync.Mutex
	dir    string
	file   *os.File // the current segment
	logcat *os.File // gomobile's stderr pipe to logcat
	lw     *logbuf.Writer
	rw     *redact.Writer
	log    *slog.Logger
}

// segOut is the logbuf's destination: the current segment and logcat.
type segOut struct{}

func (segOut) Write(p []byte) (int, error) {
	logs.mu.Lock()
	f, lc := logs.file, logs.logcat
	logs.mu.Unlock()
	if lc != nil {
		// The app's lines are in logcat already, under their own tags.
		for _, line := range bytes.SplitAfter(p, []byte("\n")) {
			if len(line) > 0 && !bytes.Contains(line, []byte(" app=")) {
				lc.Write(line)
			}
		}
	}
	if f == nil {
		return len(p), nil
	}
	return f.Write(p)
}

func init() {
	// Until StartLogging: stderr, which gomobile sends to logcat.
	logs.log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{ReplaceAttr: redact.ReplaceAttr}))
}

// logger is the process's logger.
func logger() *slog.Logger {
	logs.mu.Lock()
	defer logs.mu.Unlock()
	return logs.log
}

// StartLogging logs to rotating files in dir (the app's private files) from
// now on, and prunes old ones. Call it once, first thing at app start.
func StartLogging(dir string) (err error) {
	defer recoverErr("StartLogging", &err)
	logs.mu.Lock()
	if logs.dir != "" {
		logs.mu.Unlock()
		return nil
	}
	logs.mu.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := newSegment(dir)
	if err != nil {
		return err
	}
	var lc *os.File
	if fd, err := unix.Dup(2); err == nil {
		lc = os.NewFile(uintptr(fd), "logcat")
	}
	lw := logbuf.New(segOut{}, 0, 0, 0)
	rw := redact.NewWriter(lw)
	h := logbuf.Handler(slog.NewTextHandler(rw, &slog.HandlerOptions{ReplaceAttr: redact.ReplaceAttr}), lw, slog.LevelError)
	log := slog.New(h)
	logs.mu.Lock()
	logs.dir, logs.file, logs.logcat, logs.lw, logs.rw, logs.log = dir, f, lc, lw, rw, log
	logs.mu.Unlock()
	slog.SetDefault(log)
	debug.SetTraceback("all") // a crash lists every goroutine
	unix.Dup3(int(f.Fd()), 2, 0)
	prune(dir, time.Now())
	log.Info("logging to", "file", filepath.Base(f.Name()), "core", coreLabel())
	go rotate()
	return nil
}

func newSegment(dir string) (*os.File, error) {
	name := fmt.Sprintf("blite-%s-%d.log", time.Now().Format("20060102-150405"), os.Getpid())
	return os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

func rotate() {
	start := time.Now()
	for range time.Tick(time.Minute) {
		logs.mu.Lock()
		f, dir := logs.file, logs.dir
		logs.mu.Unlock()
		st, err := f.Stat()
		if err != nil || (time.Since(start) < segEvery && st.Size() < segMax) {
			continue
		}
		nf, err := newSegment(dir)
		if err != nil {
			continue
		}
		flushLogs()
		logs.mu.Lock()
		logs.file = nf
		logs.mu.Unlock()
		unix.Dup3(int(nf.Fd()), 2, 0)
		f.Close()
		start = time.Now()
		prune(dir, start)
		logger().Info("log continues", "from", filepath.Base(f.Name()))
	}
}

// ownSegment matches our segments; the number is the process ID.
var ownSegment = regexp.MustCompile(`^blite-\d{8}-\d{6}-(\d+)\.log$`)

// prune deletes logs, crash files and metrics past keepFor, then the
// oldest logs beyond keepMax.
func prune(dir string, now time.Time) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var segs []string
	for _, e := range es {
		n := e.Name()
		isLog, isCrash := ownSegment.MatchString(n), strings.HasPrefix(n, "crash-")
		if !isLog && !isCrash {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > keepFor {
			os.Remove(filepath.Join(dir, n))
			continue
		}
		if isLog {
			segs = append(segs, n)
		}
	}
	sort.Strings(segs)
	for _, n := range segs[:max(0, len(segs)-keepMax)] {
		os.Remove(filepath.Join(dir, n))
	}
	metrics.Prune(dir, now)
}

// flushLogs writes buffered lines to the file now.
func flushLogs() {
	logs.mu.Lock()
	rw, lw := logs.rw, logs.lw
	logs.mu.Unlock()
	if rw != nil {
		rw.Flush()
	}
	if lw != nil {
		lw.Flush()
	}
}

// FlushLogs writes buffered log lines and metrics to their files, e.g. when
// the app goes to the background (it may be killed there without notice).
func FlushLogs() {
	defer recoverErr("FlushLogs", nil)
	flushLogs()
	metricsFlush()
}

// Log writes one of the app's (Kotlin's) lines into the log: level is
// android.util.Log's (LevelDebug..LevelError), tag its source.
func Log(level int, tag, msg string) {
	defer recoverErr("Log", nil)
	l := slog.LevelInfo
	switch {
	case level <= LevelDebug:
		l = slog.LevelDebug
	case level == LevelWarn:
		l = slog.LevelWarn
	case level >= LevelError:
		l = slog.LevelError
	}
	logger().Log(context.Background(), l, msg, "app", tag)
}

// LogDir is the log folder ("" before StartLogging).
func LogDir() string {
	logs.mu.Lock()
	defer logs.mu.Unlock()
	return logs.dir
}

// currentLog is the segment being written ("" none).
func currentLog() string {
	logs.mu.Lock()
	defer logs.mu.Unlock()
	if logs.file == nil {
		return ""
	}
	return filepath.Base(logs.file.Name())
}

// RecentLog is the last n lines of the current log, for a quick look in
// the app.
func RecentLog(n int) string {
	defer recoverErr("RecentLog", nil)
	flushLogs()
	d, cur := LogDir(), currentLog()
	if cur == "" {
		return ""
	}
	t, err := tail(filepath.Join(d, cur), 64<<10)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(t, "\n"), "\n")
	if len(lines) > 1 {
		lines = lines[1:] // the first may be cut
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// tail is the last n bytes of the file at path.
func tail(path string, n int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.Size() > n {
		f.Seek(-n, io.SeekEnd)
	}
	b, err := io.ReadAll(f)
	return string(b), err
}
