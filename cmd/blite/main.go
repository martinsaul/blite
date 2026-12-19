// Command blite is the Blite client.
//
// Normally it runs as a tray app: the tray opens a local web UI in the default
// browser for creating and joining sessions, and every remote screen opens in
// its own native window. A share link passed as an argument (which is how the
// OS hands over blite:// links) is forwarded to the running instance.
//
//	blite                                   # tray app
//	blite 'blite://join/7K3QX9MD#secret'    # join via the running tray app (or start it)
//	blite -register                         # make this binary the blite:// handler
//
// Headless mode, for synthetic test peers and debugging:
//
//	blite -headless -create -source test -view count -for 30s
//	blite -headless -link 'https://blite.example.com/j/7K3QX9MD#secret'
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	molt "moltclient"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"blite/internal/app"
	"blite/internal/audio"
	"blite/internal/camera"
	"blite/internal/capture"
	"blite/internal/diag"
	"blite/internal/identity"
	"blite/internal/logbuf"
	"blite/internal/media"
	"blite/internal/metrics"
	"blite/internal/nui"
	certpin "blite/internal/pin"
	"blite/internal/portmap"
	"blite/internal/proto"
	"blite/internal/redact"
	"blite/internal/register"
	"blite/internal/rtc"
	"blite/internal/session"
	"blite/internal/ui"
	"blite/internal/uiscale"
	"blite/internal/update"
	"blite/internal/userinstall"
)

// Stamped by the build scripts (-X main.version=... etc.): a version name, a
// monotonic build number the server compares, and the build date. Local
// builds are "dev" with build 0. defaultChannel is the update channel used
// without -channel or BLITE_CHANNEL; defaultServer is the signaling server
// used without -server or BLITE_SERVER (BLITE_DEFAULT_SERVER at build time).
var (
	version        = "dev"
	build          = "0"
	buildDate      = ""
	defaultChannel = "stable"
	defaultServer  = "ws://localhost:8080/ws"
	// defaultServerAliases: other host names of defaultServer, comma-separated
	// (BLITE_DEFAULT_SERVER_ALIASES at build time).
	defaultServerAliases = ""
)

func clientMeta() *proto.ClientMeta {
	n, _ := strconv.Atoi(build)
	return &proto.ClientMeta{Platform: runtime.GOOS, AppVersion: version, Build: n, BuildDate: buildDate, OSVersion: osVersion()}
}

func main() {
	// Linux: the .deb's copy starts the per-user one when that is newer.
	if b, _ := strconv.ParseInt(build, 10, 64); b > 0 {
		if err := userinstall.Handover(b); err != nil && err != userinstall.ErrNoCopy {
			fmt.Fprintln(os.Stderr, "starting the per-user copy:", err)
		}
	}
	var (
		server    = flag.String("server", envOr("BLITE_SERVER", defaultServer), "signaling URL")
		headless  = flag.Bool("headless", false, "no tray or UI; run one session from flags")
		create    = flag.Bool("create", false, "headless: create a new room")
		join      = flag.String("join", "", "headless: room code to join")
		link      = flag.String("link", "", "share link (https://HOST/j/CODE#password or bshare://join/CODE?server=HOST#password); joins on the link's server")
		password  = flag.String("password", "", "room password (create: generated if empty)")
		name      = flag.String("name", "", "display name (default: the one chosen in the app, else two random words)")
		source    = flag.String("source", "", "video source: screen | test | none | a monitor:/window: source from -sources | camera:<id> from -cameras (default: screen with -headless; none in the app, where the user starts sharing)")
		sources   = flag.Bool("sources", false, "list shareable monitors and windows and exit")
		cameras   = flag.Bool("cameras", false, "list cameras, their modes and the mode each quality would use, and exit")
		showVer   = flag.Bool("version", false, "print the version and exit")
		channel   = flag.String("channel", envOr("BLITE_CHANNEL", defaultChannel), "update channel: stable | beta")
		pinned    = flag.String("pin-channel", "", "update channel chosen by hand, kept across self-updates (set by the updater)")
		view      = flag.String("view", "window", "remote video: window | count | none")
		audioArg  = flag.String("audio", "none", "headless: shared audio: none | test | system | app:<name>")
		encoder   = flag.String("encoder", os.Getenv("BLITE_ENCODER"), "force an encoder factory (e.g. x264enc)")
		relay     = flag.Bool("relay", false, "force TURN relay (ICE transport policy relay)")
		dur       = flag.Duration("for", 0, "headless: leave after this long (0 = until Ctrl-C)")
		volunteer = flag.Bool("volunteer", false, "headless: volunteer as the room's relay (relay mode)")
		resArg    = flag.String("resolution", "720p", "what we share at: 720p | 1080p | 2160p (4K)")
		modeArg   = flag.String("mode", "desktop", "what the share is tuned for: desktop (30 fps, sharp text) | game (60 fps)")
		hostFile  = flag.String("host", "", "hosted relay: keep the rooms in this JSON file open and relay them (needs BLITE_HOST_KEY)")
		uiPort    = flag.Int("ui-port", 0, "local UI port (0 = random)")
		reg       = flag.Bool("register", false, "register this binary as the bshare:// (and blite://) link handler and exit")
		unreg     = flag.Bool("unregister", false, "remove the link handler and the sign-in start entry and exit (uninstall)")
		bg        = flag.Bool("background", false, "start in the tray without opening the window (used at sign-in)")
		jsonLog   = flag.Bool("json", false, "JSON logs")
		upKbps    = flag.Int("relay-upload-kbps", 0, "relay: our upload capacity; transcoded renditions must fit in 80% of it (0 = no cap)")
		e2eeFlag  = flag.Bool("e2ee", true, "headless -create: encrypt the room's media end to end")
		udpPort   = flag.Int("udp-port", portmap.DefaultPort, "UDP port for all peer connections, opened on the router by UPnP, NAT-PMP or PCP (0 = a random port per connection, no router mapping)")
	)
	flag.Parse()
	for _, h := range strings.Split(defaultServerAliases, ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			app.BuiltInAliases = append(app.BuiltInAliases, h)
		}
	}
	certpin.Install(http.DefaultTransport.(*http.Transport))
	certpin.SetPinned(app.BuiltInPinned(*server))
	ch, pin := updateChannel(*channel, *pinned, flagSet("channel"), molt.UpdateResult() != "")

	logw = logbuf.New(stderr{}, 0, 0, 0)
	log, logOut := newLogger(logw, *jsonLog, clientMeta().Label())
	logRedact = logOut
	defer closeLogs()
	defer func() { // a panic here (the UI's loop runs on this goroutine) keeps the lines before it
		if r := recover(); r != nil {
			flushLogs()
			panic(r)
		}
	}()
	slog.SetDefault(log)
	media.Log = log
	if addr := os.Getenv("BLITE_PPROF"); addr != "" { // e.g. 127.0.0.1:6060 (memory investigations)
		go func() { log.Warn("pprof", "err", http.ListenAndServe(addr, nil)) }()
	}

	if *reg {
		exe, err := os.Executable()
		if err == nil {
			err = register.Register(register.Launcher(exe))
		}
		if err != nil {
			fatal(log, "register", err)
		}
		fmt.Println("registered bshare:// and blite:// links to", exe)
		return
	}
	if *unreg {
		if err := register.Unregister(); err != nil {
			fatal(log, "unregister", err)
		}
		fmt.Println("removed the bshare:// and blite:// link handler and the sign-in start entry")
		return
	}
	if *showVer {
		c := clientMeta()
		fmt.Printf("Bellion Share %s, built %s, %s\n", c.Label(), c.BuildDate, c.OSVersion)
		return
	}
	if *cameras {
		if camera.Report(os.Stdout) != 0 {
			closeLogs()
			os.Exit(1)
		}
		return
	}
	if *sources {
		ts, err := capture.List()
		if err != nil {
			fatal(log, "list sources", err)
		}
		for _, t := range ts {
			fmt.Printf("%-28s %s: %s\n", t.Source, t.Kind, t.Name)
		}
		return
	}
	// The OS passes a bshare:// or blite:// (or pasted https) link as a bare argument.
	if *link == "" && flag.NArg() == 1 && isLink(flag.Arg(0)) {
		*link = flag.Arg(0)
	}

	srv, err := normalizeServerFlag(*server)
	if err != nil {
		fatal(log, "server", err)
	}
	cfg := session.Config{Server: srv, Name: *name, Client: clientMeta(), View: media.ViewKind(*view), Encoder: *encoder, Relay: *relay, UploadKbps: *upKbps, SpeedTest: true, E2EE: *e2eeFlag, Log: log}
	cfg.Name = orDefault(identity.CleanName(cfg.Name), identity.FriendlyName()) // '#' is reserved for the tag
	// openPort opens our UDP port (nil = off); when mapRouter is true it also
	// maps the port on the router until Close.
	openPort := func(mapRouter bool) *rtc.Port {
		if *udpPort <= 0 {
			return nil
		}
		return rtc.NewPortOpts(*udpPort, mapRouter, log)
	}
	if *hostFile != "" {
		if cfg.Port = openPort(true); cfg.Port != nil {
			defer cfg.Port.Close()
		}
		key, err := identity.LoadOrCreate() // a stable identity, so members don't see a new key
		if err != nil {
			fatal(log, "identity key", err)
		}
		cfg.Identity = key
		runHost(cfg, log, *hostFile)
		return
	}
	if *headless {
		if cfg.Port = openPort(true); cfg.Port != nil {
			defer cfg.Port.Close()
		}
		runHeadless(cfg, log, *create, *join, *link, *password, media.SourceKind(orDefault(*source, "screen")), *audioArg, *dur, *volunteer, media.Resolution(*resArg), media.ContentMode(*modeArg))
		return
	}
	if relaunchGuarded(log) {
		return
	}
	runTray(cfg, log, *link, media.SourceKind(orDefault(*source, "none")), *uiPort, ch, pin, *bg, func() *rtc.Port {
		return openPort(app.LoadPortMap())
	})
}

// relaunchGuarded starts the tray app through the Windows crash guard
// when it was started directly, so the guard always runs with
// Blite. It reports whether this process should exit.
func relaunchGuarded(log *slog.Logger) bool {
	if runtime.GOOS != "windows" || os.Getenv("BLITE_GUARD") != "" {
		return false
	}
	if why := os.Getenv("BLITE_UNGUARDED"); why != "" { // the guard started us, unguarded
		unguarded = why
		return false
	}
	// The updater (molt-swap) launched us to check a new build: it watches
	// this process, and a relaunch through the guard would look like an exit
	// before reporting healthy, so the update would roll back. Once healthy
	// we hand over (startGuarded).
	if os.Getenv(molt.EnvHealthFile) != "" {
		unguarded = "started by molt-swap to check an update"
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		unguarded = err.Error()
		return false
	}
	g := register.Launcher(exe)
	if g == exe {
		unguarded = "no blite-guard.exe in " + filepath.Dir(filepath.Dir(exe))
		return false
	}
	if err := exec.Command(g, os.Args[1:]...).Start(); err != nil {
		unguarded = "starting " + g + ": " + err.Error()
		return false
	}
	return true
}

// unguarded is why this Windows run has no crash guard ("" = it has one, or
// isn't Windows); logged once the log file is open.
var unguarded string

// stderr writes to whatever os.Stderr is now (logToFiles may replace it).
type stderr struct{}

func (stderr) Write(b []byte) (int, error) { return os.Stderr.Write(b) }

// Our log lines go redact.Writer -> logw -> stderr: a log call only appends
// to memory, and logw's goroutine writes batches, so no media goroutine
// waits for the disk. Errors are written before the call returns.
var (
	logw      *logbuf.Writer
	logRedact *redact.Writer
)

// flushLogs writes out every log line so far (before reading the log
// files, or exiting).
func flushLogs() {
	if logRedact != nil {
		logRedact.Flush()
	}
	if logw != nil {
		logw.Flush()
	}
}

// metricsRec writes the per-second share readings next to the logs (nil:
// no log folder).
var metricsRec *metrics.Recorder

// closeLogs flushes the logs and the readings for an exit.
func closeLogs() {
	metricsRec.Close()
	flushLogs()
	if logw != nil {
		logw.Close()
	}
}

// swapStderr runs fn, which changes where stderr goes, between two batches.
func swapStderr(fn func()) {
	if logw == nil {
		fn()
		return
	}
	logw.Swap(fn)
}

func newLogger(dst io.Writer, jsonLog bool, ver string) (*slog.Logger, *redact.Writer) {
	rw := redact.NewWriter(dst)
	opts := &slog.HandlerOptions{ReplaceAttr: redact.ReplaceAttr}
	var h slog.Handler = slog.NewTextHandler(rw, opts)
	if jsonLog {
		h = slog.NewJSONHandler(rw, opts)
	}
	if lw, ok := dst.(*logbuf.Writer); ok {
		// Not at Warn: some come from the encoder and packet loops (a few
		// a minute at most, but each would wait for the disk).
		h = logbuf.Handler(h, lw, slog.LevelError)
	}
	return slog.New(h).With("version", ver), rw
}

func normalizeServerFlag(raw string) (string, error) {
	return session.NormalizeServer(raw)
}

// guardedAfterUpdate (Windows) is whether this run, which molt-swap started
// to health-check a new build and so runs without the guard, should hand
// over to a guarded instance once it is healthy. Without that, a crash in
// the run after an update left no logs and no dump.
func guardedAfterUpdate(link string) bool {
	return runtime.GOOS == "windows" && os.Getenv("BLITE_GUARD") == "" &&
		os.Getenv(molt.EnvHealthFile) != "" && link == ""
}

// startGuarded starts Blite again through the guard, in the tray, carrying
// the update outcome this run already read for the UI. molt-swap counts
// "reported healthy, then exited" as a good update.
func startGuarded(log *slog.Logger, result string) {
	exe, err := os.Executable()
	if err != nil {
		log.Warn("hand over to the crash guard", "err", err)
		return
	}
	g := register.Launcher(exe)
	if g == exe {
		return
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, molt.EnvHealthFile+"=") && !strings.HasPrefix(kv, molt.EnvUpdateResult+"=") {
			env = append(env, kv)
		}
	}
	if result != "" {
		env = append(env, molt.EnvUpdateResult+"="+result)
	}
	cmd := exec.Command(g, append(os.Args[1:], "-background")...)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		log.Warn("hand over to the crash guard", "err", err)
		return
	}
	log.Info("updated build is healthy: continuing under the crash guard", "pid", cmd.Process.Pid)
}

func flagSet(name string) (set bool) {
	flag.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return
}

func isLink(s string) bool {
	return strings.HasPrefix(s, "bshare:") || strings.HasPrefix(s, "blite:") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

func runTray(cfg session.Config, log *slog.Logger, link string, src media.SourceKind, port int, channel string, pinChannel bool, background bool, openPort func() *rtc.Port) {
	// Second launch: hand over to the running instance.
	if in, err := app.ForwardLink(link); err == nil {
		if app.ShowInstance(in) != nil && link == "" {
			app.OpenBrowser(fmt.Sprintf("http://127.0.0.1:%d/", in.Port)) // an older instance
		}
		// An installer that started us to check the install works: a copy
		// already runs (e.g. from an earlier unzip), so this one is fine.
		if err := molt.ReportHealthy(); err != nil {
			log.Warn("health report", "err", err)
		}
		return
	} else if err != app.ErrNoInstance {
		fatal(log, "join", err)
	}
	logToFiles(log)
	if d := logState().Dir; d != "" {
		metricsRec = metrics.NewRecorder(d)
		cfg.Metrics = metricsRec
	}
	// Before Fyne starts: on X11 Fyne ignores the desktop's scaling.
	uiscale.Apply(app.LoadUIScale(), log)
	if unguarded != "" {
		log.Warn("running without the crash guard", "why", unguarded)
	}
	defer log.Info(cleanExit)

	// The name the user chose in the app wins over the default: two random
	// words, never the computer's name (others see it).
	if n := identity.LoadName(); n != "" && !flagSet("name") {
		cfg.Name = n
	}
	cfg.Name = orDefault(identity.CleanName(cfg.Name), identity.FriendlyName())
	key, idErr := identity.LoadOrCreate()
	if idErr != nil {
		log.Error("identity key", "err", idErr)
	}
	cfg.Identity, cfg.Known = key, identity.LoadKnown()
	go diag.WatchModules(context.Background(), log)
	cfg.Port = openPort() // after the hand-over: one instance maps the port
	a := app.New(cfg, src)
	if idErr != nil {
		a.SetIdentityError(idErr)
	}
	certpin.SetPinned(a.PinnedHost)
	if cfg.Port != nil {
		defer cfg.Port.Close()
		cfg.Port.Watch(a.Notify)
	}
	a.Updates = update.New(cfg.Client.AppVersion, int64(cfg.Client.Build), channel, pinChannel, log)
	if a.Updates != nil {
		a.Updates.OnChange = a.Notify
	}
	if cfg.Client.Build > 0 {
		a.Exe = installDefaults(log)
	}
	a.Exit = nui.Quit
	a.Show = nui.Show
	a.ConfirmServer = nui.ConfirmServer
	rep := &reporter{server: cfg.Server, log: log, name: a.DisplayName,
		offer: a.OfferCrashReport, offerUpdate: a.OfferUpdateReport,
		base: proto.Report{Platform: runtime.GOOS, Version: cfg.Client.Label(), Build: cfg.Client.Build, OSVersion: cfg.Client.OSVersion}}
	rep.system = func(anon bool) string { return systemText(a, anon) }
	if a.Updates != nil {
		rep.update, rep.sendUpdate = a.Updates.TakeFailureReport, a.Updates.SendReport
	}
	rep.names = a.KnownNames
	a.Logs = func() any { return logState() }
	a.SendLogs = rep.send
	a.SendFeedback = rep.feedback
	a.System = func() string {
		return fmt.Sprintf("version: %s, os: %s/%s %s, cpus: %d, encoders: %s\n", clientMeta().Label(), runtime.GOOS, runtime.GOARCH,
			clientMeta().OSVersion, runtime.NumCPU(), strings.Join(media.AvailableEncoders(), ","))
	}
	a.RecentLog = func() string {
		flushLogs()
		return recentLog(logState().File, 40)
	}
	a.OpenLogs = func() error {
		d := logState().Dir
		if d == "" {
			return errors.New("no log folder")
		}
		os.MkdirAll(d, 0o700)
		return app.OpenBrowser(d)
	}
	handOff := a.Updates != nil && guardedAfterUpdate(link)
	if idErr == nil {
		go a.RunDiscord(context.Background())
	}
	if !handOff {
		if rep.update != nil {
			rep.update() // now: Started's LastResult clears the outcome
		}
		go rep.previous()
	}
	go logSystem(log)
	go func() { // per-peer and self stats while in a call, for "Send logs"
		smp := newSampler()
		for range time.Tick(30 * time.Second) {
			if st := a.State().(app.UIState).Session; st != nil {
				smp.log(log, *st)
			} else {
				smp = newSampler()
			}
		}
	}()
	srv, err := ui.Start(a, port, log)
	if err != nil {
		fatal(log, "local UI", err)
	}
	a.SetUIPort(srv.Port)
	pid := os.Getpid()
	if err := app.WriteInstance(app.Instance{Port: srv.Port, Token: srv.Token, PID: pid}); err != nil {
		log.Warn("instance file", "err", err)
	}
	defer app.RemoveInstance(pid)
	log.Info("local UI", "url", fmt.Sprintf("http://127.0.0.1:%d/", srv.Port))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		nui.Quit()
	}()

	open := nui.Show
	atStart := !handOff && updateAtStart(a.Updates)
	nui.Run(a, nui.Options{Hidden: true, OnReady: func() { // the flow below shows the window
		if a.Updates != nil {
			// The UI is listening and the tray is up: this is "healthy" for
			// molt-swap after an update. Then check now and every 6 hours.
			a.Updates.Started()
			if handOff {
				go nui.Quit()
				return
			}
			if atStart && installAtStart(a.Updates, log) {
				go nui.Quit() // molt-swap takes it from here
				return
			}
			go func() {
				for {
					a.CheckUpdate(context.Background())
					stageUpdate(a, log)
					time.Sleep(6 * time.Hour)
				}
			}()
		}
		if link != "" {
			go func() {
				if err := a.JoinLink(context.Background(), link); err != nil {
					log.Error("join", "err", err)
				}
				open()
			}()
			return
		}
		go func() {
			// After an in-call update: back into the call.
			ok, err := a.Resume(context.Background())
			if err != nil {
				log.Error("rejoin after update", "err", err)
			}
			if ok || !background || idErr != nil {
				open()
			}
		}()
	}})
	a.Shutdown()
	srv.Close()
	if handOff {
		if cfg.Port != nil {
			cfg.Port.Close() // before the new instance maps the port again
		}
		app.RemoveInstance(pid) // before the new instance looks for one
		startGuarded(log, a.Updates.Info().Result)
	}
}

// updateAtStart reports whether this start installs an available update
// before the main window: when the install can update itself, and not when
// molt-swap just started this build (a fresh update, or a rollback: that
// build is tried again at the next start) or a call waits to be rejoined.
func updateAtStart(u *update.Updater) bool {
	return u != nil && u.Info().CanApply &&
		os.Getenv(molt.EnvHealthFile) == "" && molt.UpdateResult() == "" && !app.ResumePending()
}

// startCheckTimeout bounds the update check at start-up: offline or a slow
// server must not hold the start up.
const startCheckTimeout = 8 * time.Second

// installAtStart checks for an update and, if there is one, installs it
// with a small window that shows the download and offers Skip. true: molt-swap
// runs and Blite must exit (it relaunches the new build, or this one if the
// new build fails). false: no update, Skip, or a failure: start as usual.
func installAtStart(u *update.Updater, log *slog.Logger) bool {
	cctx, cancel := context.WithTimeout(context.Background(), startCheckTimeout)
	u.Check(cctx)
	cancel()
	info := u.Info()
	if info.Available == "" || !info.CanApply {
		return false
	}
	log.Info("update at start", "build", info.Available)
	ctx, skip := context.WithCancel(context.Background())
	defer skip()
	w := nui.ShowUpdating(func() {
		log.Info("update at start: skipped")
		skip()
	})
	defer w.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				w.Progress(u.Info().Progress)
			}
		}
	}()
	// The new build starts the way this one was started (a link,
	// -background); -pin-channel is already in the updater's own args.
	if err := u.InstallAtStart(ctx, startArgs(os.Args[1:])); err != nil {
		if ctx.Err() == nil {
			log.Warn("update at start failed; starting this build", "err", err)
		}
		return false
	}
	log.Info("update at start handed to molt-swap; exiting")
	return true
}

// startArgs drops -pin-channel from args (the updater adds its own).
func startArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := strings.TrimLeft(args[i], "-")
		switch {
		case a == "pin-channel" && strings.HasPrefix(args[i], "-"):
			i++ // and its value
		case strings.HasPrefix(a, "pin-channel=") && strings.HasPrefix(args[i], "-"):
		default:
			out = append(out, args[i])
		}
	}
	return out
}

// stageUpdate downloads an available update for the next start, once no
// call is on (a download mid-call would compete with the stream).
func stageUpdate(a *app.App, log *slog.Logger) {
	if a.Updates.Info().Available == "" {
		return
	}
	for a.State().(app.UIState).Session != nil {
		time.Sleep(time.Minute)
	}
	a.Updates.Stage(context.Background())
}

func runHeadless(cfg session.Config, log *slog.Logger, create bool, join, link, password string, src media.SourceKind, audioArg string, dur time.Duration, volunteer bool, res media.Resolution, mode media.ContentMode) {
	var linkE2EE bool
	if link != "" {
		server, code, pw, e2ee, err := session.ParseLinkServer(link)
		if err != nil {
			fatal(log, "bad link", err)
		}
		join, password, linkE2EE = code, pw, e2ee
		if server != "" && !session.SameServer(server, cfg.Server) { // the link's server (headless: no questions)
			cfg.Server = server
		}
	}
	if !create && join == "" {
		fmt.Fprintln(os.Stderr, "headless needs -create, -join CODE or -link URL")
		closeLogs()
		os.Exit(2)
	}
	if d, err := logDir(); err == nil && d != "" {
		setLogs(func(l *logInfo) { l.Dir = d })
		rep := &reporter{
			server:   cfg.Server,
			log:      log,
			name:     func() string { return cfg.Name },
			base:     proto.Report{Platform: runtime.GOOS, Version: cfg.Client.Label(), Build: cfg.Client.Build, OSVersion: cfg.Client.OSVersion},
			headless: true,
		}
		go rep.previous()
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if dur > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dur)
		defer cancel()
	}
	var (
		s   *session.Session
		err error
	)
	if create {
		if password == "" {
			password = session.RandomPassword()
		}
		s, err = session.Create(ctx, cfg, password)
	} else {
		cfg.E2EE = linkE2EE
		s, err = session.Join(ctx, cfg, join, password)
	}
	if err != nil {
		fatal(log, "signaling", err)
	}
	defer s.Close()
	st := s.State()
	fmt.Printf("room %s  link %s\n", st.Room, st.Link)
	if src != "none" {
		if err := s.SetResolution(res); err != nil {
			fatal(log, "resolution", err)
		}
		if err := s.SetMode(mode); err != nil {
			fatal(log, "mode", err)
		}
		if err := s.SetSource(src); err != nil {
			fatal(log, "video source", err)
		}
		log.Info("sharing", "source", src, "encoder", s.State().Encoder)
	}
	if audioArg != "none" {
		sel := audio.Selection{Mode: audioArg}
		if name, ok := strings.CutPrefix(audioArg, "app:"); ok {
			sel = audio.Selection{Mode: "apps"}
			apps, _ := audio.ListApps()
			for _, a := range apps {
				if a.Name == name {
					sel.Apps = append(sel.Apps, a.Key)
				}
			}
		}
		if err := s.SetAudio(sel); err != nil {
			fatal(log, "audio", err)
		}
		log.Info("sharing audio", "mode", sel.Mode, "apps", sel.Apps)
	}

	if volunteer {
		if err := s.Volunteer(true); err != nil {
			fatal(log, "volunteer", err)
		}
		log.Info("volunteered as relay")
	}

	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	smp := newSampler()
	for {
		select {
		case <-ctx.Done():
			report(s)
			return
		case <-s.Done():
			log.Info("session ended")
			return
		case <-tick.C:
			smp.log(log, s.State())
		}
	}
}

func summary(st session.State) string {
	var parts []string
	for _, m := range st.Members {
		parts = append(parts, fmt.Sprintf("%s:%s frames=%d audio=%d pair=%s send=%s", m.Name, m.State, m.Frames, m.Audio, m.Pair, m.Layer))
	}
	return strings.Join(parts, "; ")
}

func report(s *session.Session) {
	fmt.Printf("final %s\n", summary(s.State()))
}

// installDefaults runs in release builds. Starting at sign-in is opt-in (the
// user turns it on in the window); when it is on, each start refreshes the
// path in case the install moved. On Windows it also makes this install the
// blite:// link handler. It returns the binary path ("" if unknown).
func installDefaults(log *slog.Logger) string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	exe, _ = filepath.EvalSymlinks(exe)
	if register.AutostartEnabled() {
		if err := register.SetAutostart(true, exe); err != nil {
			log.Warn("autostart", "err", err)
		}
	}
	// The .deb's desktop file already handles our schemes on Linux.
	if runtime.GOOS == "windows" {
		if err := register.Register(register.Launcher(exe)); err != nil {
			log.Warn("link handler", "err", err)
		}
	}
	return exe
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// updateChannel picks the update channel and whether to keep it across
// self-updates. Only a channel chosen by hand (-channel on the command line,
// or -pin-channel from a previous self-update) is kept. A build relaunched by
// molt-swap ignores -channel: builds up to 50 always passed their own stamped
// default there, which kept a wrongly stamped channel alive forever.
func updateChannel(channel, pinned string, channelSet, relaunched bool) (string, bool) {
	switch {
	case pinned != "":
		return pinned, true
	case relaunched:
		return envOr("BLITE_CHANNEL", defaultChannel), false
	}
	return channel, channelSet
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(log *slog.Logger, msg string, err error) {
	log.Error(msg, "err", err)
	closeLogs()
	os.Exit(1)
}

// systemText is system.txt in the Send logs zip: this computer, the
// encoders it has, and the app's state without the room password.
func systemText(a *app.App, anon bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "version: %s\nos: %s/%s %s\ncpus: %d\nencoders: %s\ntime: %s\n\n",
		clientMeta().Label(), runtime.GOOS, runtime.GOARCH, clientMeta().OSVersion, runtime.NumCPU(),
		strings.Join(media.AvailableEncoders(), ","), time.Now().Format(time.RFC3339))
	st := a.State().(app.UIState)
	if anon {
		// Counts and switches only: no names, rooms, servers or paths.
		in, members, sharing := st.Session != nil, 0, 0
		if in {
			members = len(st.Session.Members)
			for _, m := range st.Session.Members {
				if m.Sharing {
					sharing++
				}
			}
		}
		fmt.Fprintf(&b, "in session: %v, members: %d, sharing: %d, encrypted: %v\n", in, members, sharing, in && st.Session.Encrypted)
		fmt.Fprintf(&b, "share: resolution %s, fps %d, audio %s, upload %d kbit/s\n", st.Share.Resolution, st.Share.FPS, st.Share.Audio.Mode, st.Share.UploadKbps)
		fmt.Fprintf(&b, "autoWatch: %v, portMap: %v, e2ee: %v, discord linked: %v, custom servers: %v\n",
			st.AutoWatch, st.Share.PortMap, st.Share.E2EE, st.Discord != nil && st.Discord.User != "", st.Servers != nil && len(st.Servers.List) > 1)
		return b.String()
	}
	if st.Session != nil {
		ss := *st.Session
		ss.Link = "" // carries the room password
		st.Session = &ss
	}
	j, _ := json.MarshalIndent(st, "", "  ")
	b.Write(j)
	b.WriteString("\n")
	if t := a.Updates.SwapLog(4 << 10); t != "" {
		fmt.Fprintf(&b, "\nmolt-swap.log (end):\n%s\n", t)
	}
	return b.String()
}

// logSystem records what this computer offers for sharing, once at start.
func logSystem(log *slog.Logger) {
	log.Info("system", "os", runtime.GOOS+"/"+runtime.GOARCH, "osVersion", clientMeta().OSVersion,
		"cpus", runtime.NumCPU(), "encoders", strings.Join(media.AvailableEncoders(), ","))
	if err := noThrottle(); err != nil {
		log.Warn("power throttling opt-out failed", "err", err)
	}
	media.PrepareVideo()
}
