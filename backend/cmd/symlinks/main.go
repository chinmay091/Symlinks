package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"symlinks/internal/api"
	"symlinks/internal/models"
	"symlinks/internal/mover"
	"symlinks/internal/notify"
	"symlinks/internal/pipeline"
	"symlinks/internal/rules"
	"symlinks/internal/service"
	"symlinks/internal/store"
	"symlinks/internal/watcher"
)

const (
	rulesFile        = "rules.json"
	dbFile           = "symlinks.db"
	debounceCooldown = 3 * time.Second
	eventBufferSize  = 100
	scanInterval     = 30 * time.Second
	apiAddr          = "localhost:8384"
	pruneMaxAge      = 30 * 24 * time.Hour // 30 days
	pruneInterval    = 6 * time.Hour
)

func main() {
	logger := log.New(os.Stdout, "[symlinks] ", log.LstdFlags|log.Lmsgprefix)

	// Handle subcommands before flag parsing
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "install":
			if err := service.Install(); err != nil {
				logger.Fatalf("install failed: %v", err)
			}
			return
		case "uninstall":
			if err := service.Uninstall(); err != nil {
				logger.Fatalf("uninstall failed: %v", err)
			}
			return
		case "start":
			if err := service.Start(); err != nil {
				logger.Fatalf("start failed: %v", err)
			}
			return
		case "stop":
			if err := service.Stop(); err != nil {
				logger.Fatalf("stop failed: %v", err)
			}
			return
		case "status":
			if err := service.Status(); err != nil {
				logger.Fatalf("status failed: %v", err)
			}
			return
		case "help", "-h", "--help":
			printUsage()
			return
		}
	}

	// Parse flags for daemon mode
	dryRun := flag.Bool("dry-run", false, "preview what would happen without moving any files")
	flag.Parse()

	// Detect if running as a Windows Service
	if service.IsWindowsService() {
		logger.Println("detected Windows Service environment")
		err := service.RunAsService(func(ctx context.Context) {
			runDaemon(ctx, defaultConfig(*dryRun, logger), logger)
		}, logger)
		if err != nil {
			logger.Fatalf("service failed: %v", err)
		}
		return
	}

	// Running as foreground daemon
	if *dryRun {
		logger.Println("*** DRY-RUN MODE — no files will be moved ***")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	runDaemon(ctx, defaultConfig(*dryRun, logger), logger)
}

// daemonConfig holds what differs between a real daemon and a test one.
type daemonConfig struct {
	baseDir      string // holds rules.json and symlinks.db
	dryRun       bool
	cooldown     time.Duration
	scanInterval time.Duration
	apiAddr      string
	notifier     *notify.Notifier
}

func defaultConfig(dryRun bool, logger *log.Logger) daemonConfig {
	return daemonConfig{
		// Resolve paths relative to executable (important for service mode)
		baseDir:      resolveBaseDir(),
		dryRun:       dryRun,
		cooldown:     debounceCooldown,
		scanInterval: scanInterval,
		apiAddr:      apiAddr,
		notifier:     notify.New(notify.DefaultConfig(), logger),
	}
}

// runDaemon is the core daemon logic shared between foreground and
// service modes. It receives a context that is cancelled on shutdown
// (either SIGINT for foreground, or SCM Stop for service mode).
func runDaemon(ctx context.Context, cfg daemonConfig, logger *log.Logger) {
	rulesPath := filepath.Join(cfg.baseDir, rulesFile)
	dbPath := filepath.Join(cfg.baseDir, dbFile)

	// --- Rules ---
	hotReloader, err := rules.NewHotReloader(rulesPath, logger)
	if err != nil {
		logger.Fatalf("failed to load rules: %v", err)
	}
	ruleList := hotReloader.Rules()
	logger.Printf("loaded %d rule(s)", len(ruleList))

	// --- SQLite Event Store ---
	eventStore, err := store.Open(dbPath, logger)
	if err != nil {
		logger.Printf("WARNING: failed to open event store: %v (continuing without persistence)", err)
		eventStore = nil
	} else {
		defer eventStore.Close()
		eventStore.StartPruner(ctx, pruneMaxAge, pruneInterval)
		logger.Printf("event store opened: %s", dbPath)
	}

	// Finish or undo copies that a crash interrupted
	ledger := store.NewLedger(eventStore)
	if !cfg.dryRun {
		mover.Recover(ledger, logger)
	}

	// --- Filesystem Watcher ---
	w, err := watcher.New(ruleList, cfg.cooldown, eventBufferSize, logger)
	if err != nil {
		logger.Fatalf("failed to create watcher: %v", err)
	}
	w.Ignore = ownFiles(rulesPath, dbPath)

	// --- Scanner ---
	// Finds files the watcher can't: already there, missed, in use, too new
	scanner := watcher.NewScanner(hotReloader.Rules, func(path string, info fs.FileInfo) {
		rule, _, ok := rules.Match(path, info, hotReloader.Rules())
		if ok && !ledger.Handled(path, rule, info) {
			w.Submit(path)
		}
	}, cfg.scanInterval, logger)
	w.OnMissed = scanner.Trigger

	// Wire hot-reload
	hotReloader.OnReload = func(newRules, oldRules []models.Rule) {
		ledger.Forget()
		w.UpdateRules(newRules)
		cfg.notifier.NotifyReload(len(newRules))
	}

	// --- Event Pipeline ---
	pipe := pipeline.New(w.Events(), cfg.dryRun, ledger, logger)

	// Register result handlers
	// 1. API server metrics + event history
	stats := &api.Stats{StartTime: time.Now()}
	apiServer := api.NewServer(cfg.apiAddr, stats, hotReloader.Rules, eventStore, logger)
	pipe.OnResult(apiServer.RecordResult)

	// 2. SQLite persistence
	if eventStore != nil {
		pipe.OnResult(func(result models.Result) {
			if err := eventStore.Record(result); err != nil {
				logger.Printf("store error: %v", err)
			}
		})
	}

	// 3. Desktop notifications
	pipe.OnResult(cfg.notifier.NotifyResult)

	pipe.Start(ctx)
	go hotReloader.Watch(ctx)
	go w.Start(ctx)
	go scanner.Run(ctx)

	// --- HTTP API ---
	apiServer.Start()

	// --- Ready ---
	logger.Printf("daemon started (API: http://%s)", cfg.apiAddr)
	logger.Println("press Ctrl+C to stop")
	cfg.notifier.NotifyServiceEvent("Symlinks daemon started")

	// Block until shutdown
	<-ctx.Done()
	logger.Println("shutting down gracefully...")

	// Shutdown API server
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	apiServer.Shutdown(shutdownCtx)

	// Drain pipeline. The watcher closes its events channel on ctx.Done,
	// which ends each stage in turn.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer drainCancel()
	pipe.Drain(drainCtx)

	cfg.notifier.NotifyServiceEvent("Symlinks daemon stopped")
	logger.Println("shutdown complete")
}

// resolveBaseDir returns the directory containing the executable,
// falling back to the current working directory.
func resolveBaseDir() string {
	exe, err := os.Executable()
	if err == nil {
		dir := filepath.Dir(exe)
		// Check if rules.json exists next to executable
		if _, err := os.Stat(filepath.Join(dir, rulesFile)); err == nil {
			return dir
		}
	}
	// Fall back to current directory
	if dir, err := os.Getwd(); err == nil {
		return dir
	}
	return "."
}

// ownFiles lists the files the daemon itself needs. They may well sit in a
// source folder, if someone runs symlinks.exe from Downloads.
func ownFiles(rulesPath, dbPath string) []string {
	files := []string{rulesPath, dbPath, dbPath + "-wal", dbPath + "-shm"}
	if exe, err := os.Executable(); err == nil {
		files = append(files, exe)
	}
	return files
}

func printUsage() {
	fmt.Println(`symlinks — automated file organization daemon

Usage:
  symlinks                 Run as foreground daemon
  symlinks --dry-run       Preview mode (no files moved)
  symlinks install         Install as Windows Service (requires admin)
  symlinks uninstall       Remove Windows Service (requires admin)
  symlinks start           Start the Windows Service
  symlinks stop            Stop the Windows Service
  symlinks status          Check Windows Service status
  symlinks help            Show this help

API:
  http://localhost:8384/api/status   Daemon metrics
  http://localhost:8384/api/rules    Current rules
  http://localhost:8384/api/events   Recent events
  http://localhost:8384/api/ws       WebSocket live feed`)
}
