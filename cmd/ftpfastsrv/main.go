package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ftpfast"
	"ftpfast/src/auth"
	"ftpfast/src/config"
	"ftpfast/src/ftp"
	"ftpfast/src/multipart"
	"ftpfast/src/telemetry"
)

func main() {
	os.Exit(runDaemon(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, nil))
}

func runDaemon(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, extSigCh <-chan os.Signal) int {
	fs := flag.NewFlagSet("ftpfastsrv", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "/etc/ftpfast/ftpfastsrv.yaml", "path to ftpfastsrv.yaml")
	hashPass := fs.Bool("hash-password", false, "read password from stdin and output Argon2id PHC hash")

	showVersion := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() {
		fmt.Fprintln(stderr, ftpfast.ServerBanner())
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Usage: ftpfastsrv [flags]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 1
	}
	if *showVersion {
		fmt.Fprintln(stdout, ftpfast.ServerBanner())
		return 0
	}

	if *hashPass {
		raw, err := io.ReadAll(io.LimitReader(stdin, 4096))
		if err != nil {
			fmt.Fprintf(stderr, "error reading password: %v\n", err)
			return 1
		}
		pw := strings.TrimRight(string(raw), "\r\n")
		if pw == "" {
			fmt.Fprintln(stderr, "error: password on stdin cannot be empty")
			return 1
		}
		phc, err := auth.DefaultHashPassword(pw)
		if err != nil {
			fmt.Fprintf(stderr, "error hashing password: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, phc)
		return 0
	}

	cfg, err := config.LoadServerConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "config error: %v\n", err)
		return 1
	}

	log := telemetry.NewLogger(stderr, cfg.Telemetry.LogFormat, cfg.Telemetry.LogLevel)
	metrics := telemetry.NewMetrics()

	eng, err := multipart.NewEngine(multipart.EngineConfig{
		StateDir:            cfg.Multipart.StateDir,
		DefaultPartSize:     cfg.Multipart.DefaultPartSizeMiB << 20,
		UploadConcurrency:   cfg.Multipart.UploadConcurrency,
		DownloadConcurrency: cfg.Multipart.DownloadConcurrency,
		SlabBufferBytes:     cfg.Multipart.SlabBufferMiB << 20,
		SpillToDisk:         cfg.Multipart.SpillToDisk,
		SyncOnCommit:        cfg.Storage.SyncOnCommit,
	}, metrics, log)
	if err != nil {
		log.Error("failed to initialize multipart engine", "err", err)
		return 1
	}

	var sweepCancel context.CancelFunc
	startSweeper := func(c *config.ServerConfig) {
		if sweepCancel != nil {
			sweepCancel()
			sweepCancel = nil
		}
		if c.Multipart.OrphanSweeper.Enabled {
			sCtx, cancel := context.WithCancel(ctx)
			sweepCancel = cancel
			eng.StartSweeper(sCtx, c.SweepIntervalDur, c.SweepMaxAgeDur, c.Multipart.OrphanSweeper.DryRun)
		}
	}
	startSweeper(cfg)
	defer func() {
		if sweepCancel != nil {
			sweepCancel()
		}
	}()

	var httpSrv *telemetry.HTTPServer
	if cfg.Telemetry.HealthListenAddr != "" {
		httpSrv, err = telemetry.StartHTTPServer(cfg.Telemetry.HealthListenAddr, metrics, log)
		if err != nil {
			log.Error("failed to start telemetry HTTP server", "err", err)
			return 1
		}
		log.Info("telemetry HTTP server listening", "addr", httpSrv.Addr())
	}

	ftpSrv, err := ftp.NewServer(cfg, eng, metrics, log)
	if err != nil {
		if httpSrv != nil {
			_ = httpSrv.Shutdown(context.Background())
		}
		log.Error("failed to create FTP server", "err", err)
		return 1
	}
	if err := ftpSrv.Start(); err != nil {
		if httpSrv != nil {
			_ = httpSrv.Shutdown(context.Background())
		}
		log.Error("failed to bind FTP listener", "err", err)
		return 1
	}
	log.Info("ftpfastsrv listening", "addr", ftpSrv.Addr())

	sigCh := extSigCh
	if sigCh == nil {
		localSig := make(chan os.Signal, 4)
		signal.Notify(localSig, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(localSig)
		sigCh = localSig
	}

	for {
		select {
		case <-ctx.Done():
			return shutdownDaemon(ftpSrv, httpSrv, log)
		case sig := <-sigCh:
			switch sig {
			case syscall.SIGHUP:
				newCfg, rErr := config.LoadServerConfig(*cfgPath)
				if rErr != nil {
					log.Error("SIGHUP config reload failed; keeping active config", "err", rErr)
					continue
				}
				if rErr := ftpSrv.Reload(newCfg); rErr != nil {
					log.Error("SIGHUP server reload failed", "err", rErr)
					continue
				}
				startSweeper(newCfg)
			case syscall.SIGTERM, syscall.SIGINT:
				log.Info("received shutdown signal; draining active connections", "signal", sig.String())
				return shutdownDaemon(ftpSrv, httpSrv, log)
			}
		}
	}
}

func shutdownDaemon(ftpSrv *ftp.Server, httpSrv *telemetry.HTTPServer, log *telemetry.Logger) int {
	drainCtx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := ftpSrv.Shutdown(drainCtx); err != nil {
		log.Warn("FTP drain timeout reached; closed remaining connections", "err", err)
	}
	if httpSrv != nil {
		hCtx, hCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(hCtx)
		hCancel()
	}
	log.Info("ftpfastsrv stopped cleanly")
	return 0
}
