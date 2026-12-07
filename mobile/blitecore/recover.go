package blitecore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"
)

// A panic in a facade call or a callback it runs is caught (where Go lets
// us: not in the core's own goroutines, whose crash traceback goes to the
// log on fd 2): it is logged, saved as a crash file for the next start's
// crash report, and the call returns an error instead of killing the app.

// recoverErr is deferred by exported calls; err (may be nil) gets the
// panic as an error.
func recoverErr(where string, err *error) {
	p := recover()
	if p == nil {
		return
	}
	stack := debug.Stack()
	savePanic(where, p, stack)
	if err != nil {
		*err = fmt.Errorf("blitecore: %s: internal error: %v", where, p)
	}
}

// recovered runs f, catching a panic (for goroutines we start).
func recovered(where string, f func()) {
	defer recoverErr(where, nil)
	f()
}

func savePanic(where string, p any, stack []byte) {
	logger().Error("panic caught", "in", where, "panic", fmt.Sprint(p), "stack", string(stack))
	flushLogs()
	text := fmt.Sprintf("Go panic in %s (recovered): %v\n\n%s", where, p, stack)
	if err := WriteCrashFile("go", text); err != nil {
		logger().Warn("crash file", "err", err)
	}
}

// WriteCrashFile saves a crash description (kind: go, java, exit, anr...)
// in the log dir, for SendCrashReports on the next start. Kotlin's
// uncaught-exception handler calls it too.
func WriteCrashFile(kind, text string) error {
	d := LogDir()
	if d == "" {
		return errors.New("no log dir")
	}
	name := fmt.Sprintf("crash-%s-%s-%d.txt", kind, time.Now().Format("20060102-150405.000"), os.Getpid())
	return os.WriteFile(filepath.Join(d, name), []byte(text), 0o600)
}
