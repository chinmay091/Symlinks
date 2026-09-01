package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"symlinks/internal/api"
	"symlinks/internal/models"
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
			runDaemon(ctx, *dryRun, logger)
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

	runDaemon(ctx, *dryRun, logger)
}

// runDaemon is the core daemon logic shared between foreground and
// service modes. It receives a context that is cancelled on shutdown
// (either SIGINT for foreground, or SCM Stop for service mode).
func runDaemon(ctx context.Context, dryRun bool, logger *log.Logger) {
	// Resolve paths relative to executable (important for service mode)
	baseDir := resolveBaseDir()
	rulesPath := filepath.Join(baseDir, rulesFile)
	dbPath := filepath.Join(baseDir, dbFile)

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

	// --- Desktop Notifier ---
	desktopNotifier := notify.New(notify.DefaultConfig(), logger)

	// --- Filesystem Watcher ---
	w, err := watcher.New(ruleList, debounceCooldown, eventBufferSize, logger)
	if err != nil {
		logger.Fatalf("failed to create watcher: %v", err)
	}

	// Wire hot-reload
	hotReloader.OnReload = func(newRules, oldRules []models.Rule) {
		w.UpdateRules(newRules)
		desktopNotifier.NotifyReload(len(newRules))
	}
	go hotReloader.Watch(ctx)

	// --- Event Pipeline ---
	go w.Start(ctx)

	var producersWG sync.WaitGroup

	mergedEvents := make(chan models.FileEvent, eventBufferSize)
	producersWG.Add(1)
	go func() {
		defer producersWG.Done()
		for event := range w.Events() {
			mergedEvents <- event
		}
	}()

	pipe := pipeline.New(mergedEvents, dryRun, logger)

	// Register result handlers
	// 1. API server metrics + event history
	stats := &api.Stats{StartTime: time.Now()}
	apiServer := api.NewServer(apiAddr, stats, hotReloader.Rules, eventStore, logger)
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
	pipe.OnResult(desktopNotifier.NotifyResult)

	pipe.Start(ctx)

	// --- HTTP API ---
	apiServer.Start()

	// --- Self-Healing Scanner ---
	scanDirs := make([]string, 0, len(ruleList))
	for _, r := range ruleList {
		scanDirs = append(scanDirs, r.Source)
	}
	scanner := watcher.NewScanner(scanDirs, scanInterval, logger)
	go func() {
		found := make(chan watcher.FileEntry, eventBufferSize)
		producersWG.Add(1)
		go func() {
			defer producersWG.Done()
			for entry := range found {
				rule, matched := matchEntryToRule(entry.Path, hotReloader.Rules())
				if !matched {
					continue
				}
				fileName := filepath.Base(entry.Path)
				logger.Printf("HEAL: re-injecting '%s' (missed by fsnotify)", fileName)
				mergedEvents <- models.FileEvent{
					SourcePath:  entry.Path,
					DestPath:    filepath.Join(rule.Destination, fileName),
					FileName:    fileName,
					Rule:        rule,
					Timestamp:   time.Now(),
					FileSize:    entry.Size,
					FileModTime: entry.ModTime,
					DryRun:      dryRun,
				}
			}
		}()
		scanner.Run(ctx, found)
	}()

	// --- Ready ---
	logger.Printf("daemon started (API: http://%s)", apiAddr)
	logger.Println("press Ctrl+C to stop")
	desktopNotifier.NotifyServiceEvent("Symlinks daemon started")

	// Block until shutdown
	<-ctx.Done()
	logger.Println("shutting down gracefully...")

	// Shutdown API server
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	apiServer.Shutdown(shutdownCtx)

	// Wait for event producers to finish, then safely close channel
	producersWG.Wait()
	close(mergedEvents)

	// Drain pipeline
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer drainCancel()
	pipe.Drain(drainCtx)

	desktopNotifier.NotifyServiceEvent("Symlinks daemon stopped")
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

// matchEntryToRule finds the first rule matching a file path.
func matchEntryToRule(path string, ruleList []models.Rule) (models.Rule, bool) {
	cleanPath := filepath.Clean(path)
	for _, rule := range ruleList {
		cleanSource := filepath.Clean(rule.Source)
		if !strings.HasPrefix(cleanPath, cleanSource) {
			continue
		}
		exts := rule.EffectiveExtensions()
		if len(exts) > 0 {
			ext := strings.ToLower(filepath.Ext(path))
			found := false
			for _, aext := range exts {
				if ext == strings.ToLower(aext) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		return rule, true
	}
	return models.Rule{}, false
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
