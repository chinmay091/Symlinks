# Symlinks

Symlinks is a high-performance, automated file organization daemon built in Go. It watches designated source directories, matches files against a rich set of rules, and automatically routes them through a robust processing pipeline (move, copy, compress, rename) with cross-filesystem integrity verification and conflict resolution.

The entire application compiles into a single, zero-dependency executable (`symlinks.exe`) that contains a background daemon, a Windows Service manager, an HTTP API, an SQLite audit log, and an embedded Web Dashboard.

## Features

- **Rich Rule Engine**: Route files based on extensions, glob patterns, regex, minimum/maximum size, or file age.
- **Concurrent Processing Pipeline**: A 4-stage channel-based architecture (Match → Transform → Execute → Notify) that moves 10,000 files on one drive 1.7× as fast as a single loop doing the same work ([benchmarks](BENCHMARKS.md)).
- **Cross-Filesystem Integrity**: Fast-path atomic renaming on the same filesystem, with a fallback to `copy + SHA-256 verify + delete` for cross-drive moves.
- **Conflict Resolution**: Define how to handle destination collisions (`rename` to auto-suffix, which is the default, `overwrite`, `skip`, or `keep_newest`).
- **Windows Service Integration**: Natively runs as a background Windows Service (`install`, `start`, `stop`, `status`).
- **Embedded Web Dashboard**: View real-time daemon metrics, active rules, and a live WebSocket event feed on a beautiful dark-mode UI served directly from the Go binary.
- **SQLite Audit Log**: Persistent, queryable history of all file operations powered by a pure-Go SQLite driver (no CGO required).
- **Hot-Reload**: Edit your configuration on the fly. The daemon dynamically reloads rules and updates filesystem watchers without dropping events.
- **Dry-Run Mode**: Test your rules safely without touching any files.

## Architecture

```text
┌──────────────────────────────────────────────────────────────────────────┐
│                        symlinks.exe (Single Binary)                      │
│                                                                          │
│  ┌─────────┐    ┌──────────────────────────────────────────────────┐     │
│  │ CLI     │    │              Foreground Daemon                   │     │
│  │ Dispatch│───▶│                                                  │     │
│  │         │    │  Watcher ──chan──▶ Pipeline ──chan──▶ Handlers   │     │
│  │ install │    │    │               │  │  │  │          │  │  │   │     │
│  │ start   │    │    ├─ fsnotify     │  M  T  E          │  A  S   │     │
│  │ stop    │    │    ├─ recursive    │  a  r  x          │  P  Q   │     │
│  │ status  │    │    └─ debounce     │  t  a  e          │  I  L   │     │
│  │ --dry-  │    │                    │  c  n  c          │     i   │     │
│  │  run    │    │  Scanner ──heal──▶ │  h  s  u          │  W  t   │     │
│  │         │    │    └─ full scan    │     f  t          │  S  e   │     │
│  └─────────┘    │                    │     o  o          │         │     │
│                 │  Hot Reload ──────▶│     r  r          │  🔔     │     │
│                 │    └─ atomic.Ptr   │     m              │  toast  │     │
│                 │                    │                    │         │     │
│  ┌──────────────┤  HTTP Server ◀──── API ◀──── Dashboard  │         │     │
│  │ embed.FS     │    :8384          status/rules/events   │         │     │
│  │ index.html   │                    │                    │         │     │
│  │ app.js       │  Windows Service   │                    │         │     │
│  └──────────────┴────┴───────────────┴────────────────────┴─────────┘    │
└──────────────────────────────────────────────────────────────────────────┘
```

## Getting Started

### 1. Build the Binary

You need Go 1.25+ installed on a Windows machine.

```powershell
cd backend
go build -o symlinks.exe ./cmd/symlinks
```

*(This compiles everything—including the frontend dashboard and the SQLite database driver—into a 19 MB standalone `symlinks.exe`. The [released](https://github.com/chinmay091/Symlinks/releases) one is 13 MB, as it leaves out debug information.)*

### 2. Configure Rules

Create a `rules.json` file in the same directory as the executable. 

Example configuration:

```json
[
  {
    "source": "C:\\Users\\YourName\\Downloads",
    "destination": "D:\\Documents\\PDFs",
    "allowed_extensions": [".pdf"],
    "on_conflict": "rename"
  },
  {
    "source": "C:\\Users\\YourName\\Downloads",
    "destination": "D:\\Documents\\Images",
    "match": {
      "extensions": [".jpg", ".png", ".gif"],
      "min_size_bytes": 1024
    },
    "recursive": true,
    "on_conflict": "skip"
  }
]
```

Which files a rule picks up:

- Files that are **already in** the source folder are organized too, when the daemon starts and when you add a rule. Use `--dry-run` first to see what would move.
- The first rule that matches a file wins. Subfolders are only included with `"recursive": true`.
- Files that another program is still using are left alone and tried again every 30 seconds.
- Files that already are in a rule's destination folder stay there, even if that folder is inside the source.
- `copy` rules copy each version of a file once, and remember that across restarts.
- A file that fails (for example because the destination drive is missing) is reported once, and tried again when it changes, when `rules.json` changes, or after a restart.
- Windows system files and the daemon's own files are never touched.

Rules with a misspelled `on_conflict`, no source or no destination are rejected: the daemon won't start with them, and a running daemon keeps its previous rules.

### 3. Run the Daemon

You can run the daemon in the foreground to test it:

```powershell
.\symlinks.exe
```

Or, test your configuration safely without actually moving files:

```powershell
.\symlinks.exe --dry-run
```

### 4. Open the Web Dashboard

While the daemon is running, open your web browser and go to:
**`http://localhost:8384`**

Here you can view the live WebSocket event feed, check active rules, and query the SQLite audit history.

## Windows Service Integration

To run Symlinks automatically in the background (even after reboots), install it as a Windows Service. 

*Note: Run PowerShell as an Administrator for these commands.*

```powershell
# Register the service (auto-starts on boot)
.\symlinks.exe install

# Start the service immediately
.\symlinks.exe start

# Check the service status
.\symlinks.exe status

# Stop and uninstall
.\symlinks.exe stop
.\symlinks.exe uninstall
```

## API Endpoints

The HTTP API is available on port `8384`.

- `GET /api/status` — Live metrics (files processed, bytes moved, uptime)
- `GET /api/rules` — Currently active routing rules
- `GET /api/events` — Recent operations (in-memory ring buffer)
- `GET /api/events/history` — Query the SQLite persistent audit log (supports `?limit=`, `?status=`)
- `WS /api/ws` — Real-time WebSocket event feed

## Tests

```powershell
cd backend
go test ./...
```

CI runs them with the race detector (`go test -race ./...`), which needs a C compiler such as MinGW-w64.
