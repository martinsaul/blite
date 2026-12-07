package blitecore

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"blite/internal/metrics"
	"blite/internal/proto"
	"blite/internal/redact"
	"blite/internal/sigclient"
)

// Reports go to the signaling server (POST /v1/report) as the desktop's
// do: "user" for Send logs (log tails plus a zip of whole logs, metrics and
// system.txt), "crash" for an earlier run's crash, once each.
const (
	reportTail  = 128 << 10 // bytes of each log in Log
	reportLog   = 448 << 10 // all of Log (the server takes 512 KB)
	crashRead   = 384 << 10
	zipFiles    = 6
	zipFileMax  = 32 << 20
	zipMetrics  = 3
	zipMax      = 8 << 20 // the server takes 12 MB of JSON: base64 grows it a third
	sendTimeout = 60 * time.Second
	sentList    = "sent.txt"
)

// crashMarks in a log mean that run crashed (Go runtime).
var crashMarks = []string{"fatal error:", "panic:", "SIGSEGV", "SIGABRT", "unexpected signal"}

// report is a Report with our platform, version and name filled in.
func (c *Client) report(kind string) proto.Report {
	m := c.meta()
	return proto.Report{Platform: platform, Version: m.Label(), Build: m.Build, OSVersion: m.OSVersion, Name: c.DisplayName(), Kind: kind}
}

// SendReport sends this run's log and the two newest others, plus a zip of
// the logs, metrics and system info, to server (a signaling URL; "" = the
// default). kind is "user" for Send logs. note is the user's text. It
// blocks (call it off the UI thread) and returns JSON
// {"sent":"15:04","zipBytes":N,"files":[...]}.
func (c *Client) SendReport(server, kind, note string) (res string, err error) {
	defer recoverErr("SendReport", &err)
	if server == "" {
		server = DefaultServer
	}
	FlushLogs()
	dir := LogDir()
	if dir == "" {
		return "", errors.New("no log folder")
	}
	es, _ := os.ReadDir(dir)
	var logNames []string
	for _, e := range es {
		if ownSegment.MatchString(e.Name()) {
			logNames = append(logNames, e.Name())
		}
	}
	sort.Strings(logNames)
	picked := pickUserLogs(logNames, currentLog())
	if len(picked) == 0 {
		return "", errors.New("no log files yet")
	}
	var b strings.Builder
	for _, n := range picked {
		t, _ := tail(filepath.Join(dir, n), reportTail)
		fmt.Fprintf(&b, "===== %s\n%s\n", n, redact.Text(t))
	}
	rep := c.report(kind)
	rep.File, rep.Log, rep.Note = strings.Join(picked, ", "), capTail(b.String(), reportLog), redact.Text(note)
	var zipped []string
	if kind == "user" { // the server takes a zip only with these
		z, names, zerr := buildZip(dir, logNames, metrics.Newest(dir, zipMetrics), c.systemText())
		if zerr != nil {
			logger().Warn("log zip", "err", zerr)
		}
		rep.Zip, zipped = z, names
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	err = sigclient.SendReport(ctx, server, rep)
	if err != nil && len(rep.Zip) > 0 && ctx.Err() == nil {
		logger().Warn("logs with zip refused, sending without", "err", err)
		rep.Zip = nil
		err = sigclient.SendReport(ctx, server, rep)
	}
	if err != nil {
		logger().Warn("report not sent", "kind", kind, "err", err)
		return "", err
	}
	now := time.Now()
	logger().Info("report sent", "kind", kind, "files", rep.File, "zipBytes", len(rep.Zip), "zipped", strings.Join(zipped, ","), "note", note != "")
	out, _ := json.Marshal(map[string]any{"sent": now.Format("15:04"), "at": now.UnixMilli(), "zipBytes": len(rep.Zip), "files": picked})
	return string(out), nil
}

// pickUserLogs is this run's log (current) and the two newest others,
// oldest first.
func pickUserLogs(names []string, current string) []string {
	var out []string
	for i := len(names) - 1; i >= 0 && len(out) < 2; i-- {
		if names[i] != current {
			out = append(out, names[i])
		}
	}
	for _, n := range names {
		if n == current {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// capTail keeps the end of s within n bytes.
func capTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "[...]\n" + s[len(s)-n:]
}

// buildZip packs system.txt, the newest zipFiles of logs (oldest first)
// and the metrics files bins, dropping the oldest logs until it fits
// zipMax.
func buildZip(dir string, logNames, bins []string, system string) ([]byte, []string, error) {
	names := logNames
	if len(names) > zipFiles {
		names = names[len(names)-zipFiles:]
	}
	crashes := crashFiles(dir)
	for {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		if system != "" {
			w, _ := zw.Create("system.txt")
			io.WriteString(w, redact.Text(system))
		}
		for _, n := range append(append([]string(nil), names...), crashes...) {
			t, err := tail(filepath.Join(dir, n), zipFileMax)
			if err != nil {
				continue
			}
			w, err := zw.Create(n)
			if err != nil {
				return nil, nil, err
			}
			io.WriteString(w, redact.Text(t))
		}
		for _, n := range bins { // numbers only: nothing to redact
			b, err := os.ReadFile(filepath.Join(dir, n))
			if err != nil || len(b) > zipFileMax {
				continue
			}
			w, err := zw.Create(n)
			if err != nil {
				return nil, nil, err
			}
			w.Write(b)
		}
		if err := zw.Close(); err != nil {
			return nil, nil, err
		}
		if buf.Len() <= zipMax {
			return buf.Bytes(), names, nil
		}
		if len(names) == 0 {
			return nil, nil, errors.New("logs too large to zip")
		}
		names = names[1:]
	}
}

func crashFiles(dir string) []string {
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		if strings.HasPrefix(e.Name(), "crash-") && strings.HasSuffix(e.Name(), ".txt") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// SendCrashReports sends what earlier runs left: logs of runs that crashed
// in Go, and crash files (Kotlin exceptions, exit reasons from the system:
// ANRs, native crashes), each once, as kind "crash". It blocks; it returns
// how many it sent and stops at the first failure (offline: next start).
func (c *Client) SendCrashReports(server string) (n int, err error) {
	defer recoverErr("SendCrashReports", &err)
	if server == "" {
		server = DefaultServer
	}
	dir := LogDir()
	if dir == "" {
		return 0, errors.New("no log folder")
	}
	sent := readSent(dir)
	type item struct{ name, log, note string }
	var todo []item
	es, _ := os.ReadDir(dir)
	cur := currentLog()
	var checked, present []string // segments without a crash: not read again
	for _, e := range es {
		name := e.Name()
		present = append(present, name)
		if sent[name] || name == cur {
			continue
		}
		switch {
		case ownSegment.MatchString(name):
			t, err := tail(filepath.Join(dir, name), crashRead)
			if err != nil {
				continue
			}
			i := firstMark(t)
			if i < 0 {
				checked = append(checked, name)
				continue
			}
			// Some lines before the crash, then as much of it as fits.
			from := strings.LastIndex(t[:max(0, i-16<<10)], "\n") + 1
			note := strings.TrimSpace(strings.SplitN(t[i:], "\n", 2)[0])
			todo = append(todo, item{name, capHead(redact.Text(t[from:]), reportLog), redact.Text(note)})
		case strings.HasPrefix(name, "crash-") && strings.HasSuffix(name, ".txt"):
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			t := redact.Text(string(b))
			todo = append(todo, item{name, capHead(t, reportLog), strings.TrimSpace(strings.SplitN(t, "\n", 2)[0])})
		}
	}
	keepSent(dir, sent, present, checked)
	for _, it := range todo {
		rep := c.report("crash")
		rep.File, rep.Log, rep.Note = it.name, it.log, it.note
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := sigclient.SendReport(ctx, server, rep)
		cancel()
		if err != nil {
			logger().Warn("crash report", "file", it.name, "err", err)
			return n, err
		}
		markSent(dir, it.name)
		n++
		logger().Info("crash report sent", "file", it.name, "note", it.note)
	}
	return n, nil
}

func firstMark(t string) int {
	best := -1
	for _, m := range crashMarks {
		if i := strings.Index(t, m); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	return best
}

// capHead keeps the start of s within n bytes (a crash's first lines say
// most).
func capHead(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n[...]\n"
}

func readSent(dir string) map[string]bool {
	sent := map[string]bool{}
	if b, err := os.ReadFile(filepath.Join(dir, sentList)); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if l != "" {
				sent[l] = true
			}
		}
	}
	return sent
}

// keepSent rewrites the sent list: what of it still exists, plus names.
func keepSent(dir string, sent map[string]bool, present, names []string) {
	var b strings.Builder
	for _, n := range present {
		if sent[n] {
			fmt.Fprintln(&b, n)
		}
	}
	for _, n := range names {
		fmt.Fprintln(&b, n)
	}
	os.WriteFile(filepath.Join(dir, sentList), []byte(b.String()), 0o600)
}

func markSent(dir, name string) {
	f, err := os.OpenFile(filepath.Join(dir, sentList), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	fmt.Fprintln(f, name)
	f.Close()
}
