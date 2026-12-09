// Command observer watches USB cameras, detects motion, records incidents
// and sends alerts to Telegram and Matrix. See README.md.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/alexeevp/observer-dvr/internal/camera"
	"github.com/alexeevp/observer-dvr/internal/config"
	"github.com/alexeevp/observer-dvr/internal/logx"
	"github.com/alexeevp/observer-dvr/internal/notify"
	"github.com/alexeevp/observer-dvr/internal/records"
	"github.com/alexeevp/observer-dvr/internal/web"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "hash-password":
			hashPassword()
			return
		case "set-auth":
			setAuth(os.Args[2:])
			return
		case "version", "-version", "--version":
			fmt.Println(version)
			return
		}
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "observer:", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", "/etc/observer/config.json", "configuration file")
	listen := flag.String("listen", "", "listen address, overrides the config (e.g. :54654)")
	dataDir := flag.String("data", "", "data directory, overrides the config")
	debug := flag.Bool("debug", false, "enable debug logging")
	demo := flag.Bool("demo", false, "use two synthetic cameras instead of USB devices")
	pprofAddr := flag.String("pprof", "", "serve Go profiling data on this address, e.g. 127.0.0.1:6060 (off by default)")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	buf := logx.NewBuffer(5000)
	// journald adds its own timestamps.
	underSystemd := os.Getenv("INVOCATION_ID") != ""
	log := logx.New(os.Stderr, buf, level, !underSystemd)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	c := cfg.Get()
	if *listen != "" {
		c.Listen = *listen
	}
	if *dataDir != "" {
		c.DataDir = *dataDir
	}
	if c.Auth.User == "" {
		log.Warn("web authentication is off; set a user in Settings or run 'observer set-auth'")
	}

	recs, err := records.Open(filepath.Join(c.DataDir, "records"), log)
	if err != nil {
		return fmt.Errorf("open records: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	n := notify.New(cfg.Get, log)
	cams := camera.NewManager(cfg, recs, n, log, *demo)
	n.SetMuteHandler(cams.MuteFor)
	go n.Run(ctx)

	camsDone := make(chan struct{})
	go func() {
		cams.Run(ctx)
		close(camsDone)
	}()

	if *pprofAddr != "" {
		startPprof(*pprofAddr, log)
	}

	srv := &web.Server{
		Cfg: cfg, Cams: cams, Recs: recs, Notify: n, Logs: buf, Log: log,
		Version: version, Started: time.Now(),
	}
	httpSrv := &http.Server{
		Addr:              c.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("observer started", "version", version, "listen", c.Listen, "config", *cfgPath, "data", c.DataDir, "demo", *demo)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		stop()
		<-camsDone
		return fmt.Errorf("http: %w", err)
	}
	log.Info("shutting down")
	shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shCtx)
	select {
	case <-camsDone:
	case <-time.After(10 * time.Second):
		log.Warn("cameras did not stop in time")
	}
	log.Info("stopped")
	return nil
}

// startPprof serves runtime profiles on a separate listener so they are
// never exposed through the web UI port.
func startPprof(addr string, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	go func() {
		log.Warn("profiling endpoint enabled", "addr", addr)
		if err := http.ListenAndServe(addr, mux); err != nil {
			log.Error("profiling endpoint failed", "err", err)
		}
	}()
}

// hashPassword reads a password from stdin and prints its hash.
func hashPassword() {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(os.Stderr, "read password:", err)
		os.Exit(1)
	}
	pw := strings.TrimRight(line, "\r\n")
	if pw == "" {
		fmt.Fprintln(os.Stderr, "empty password")
		os.Exit(1)
	}
	h, err := config.HashPassword(pw)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(h)
}

// setAuth writes web credentials into the config file.
func setAuth(args []string) {
	fs := flag.NewFlagSet("set-auth", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/observer/config.json", "configuration file")
	user := fs.String("user", "", "user name (empty disables authentication)")
	hashFile := fs.String("hash-file", "", "file containing a hash made by 'observer hash-password'")
	_ = fs.Parse(args)
	var hash string
	if *hashFile != "" {
		data, err := os.ReadFile(*hashFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		hash = strings.TrimSpace(string(data))
		if !strings.HasPrefix(hash, "pbkdf2-sha256$") {
			fmt.Fprintln(os.Stderr, "invalid hash")
			os.Exit(1)
		}
	}
	if *user != "" && hash == "" {
		fmt.Fprintln(os.Stderr, "-hash-file is required with -user")
		os.Exit(1)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := cfg.Update(func(c *config.Config) {
		c.Auth = config.Auth{User: *user, PasswordHash: hash}
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("web credentials updated")
}
